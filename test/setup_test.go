//go:build e2e

// Package test runs two real gateways with real PostgreSQL, Redis and NATS, and breaks them.
// Only the model providers are fake.
//
//	go test -count=1 -tags e2e -v ./test
package test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const adminKey = "test-admin-key-of-30-characters"

const maxSeconds = 4 // the longest time a request may take

type system struct {
	t        *testing.T
	env      []string
	bin      string
	gateways [2]*exec.Cmd
	address  [2]string
	first    *fakeProvider
	second   *fakeProvider
	db       *pgxpool.Pool
	redis    *redis.Client
	names    map[string]string // containers
	logs     string
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func (s *system) run(name string, args ...string) string {
	s.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = s.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		s.t.Fatalf("%s %v: %v\n%s", name, args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

func start(t *testing.T) *system {
	s := &system{t: t, env: os.Environ(), names: map[string]string{}, logs: t.TempDir(), bin: filepath.Join(t.TempDir(), "setu")}
	s.first, s.second = newProvider(t), newProvider(t)
	postgres, redisPort, nats := freePort(t), freePort(t), freePort(t)
	id := fmt.Sprintf("setu-test-%d-", os.Getpid())
	container := func(name string, port, inside int, args ...string) {
		s.names[name] = id + name
		t.Cleanup(func() { exec.Command("docker", "rm", "-fv", id+name).Run() })
		s.run("docker", append([]string{"run", "-d", "--name", id + name, "-p", fmt.Sprintf("127.0.0.1:%d:%d", port, inside)}, args...)...)
	}
	container("postgres", postgres, 5432, "-e", "POSTGRES_PASSWORD=test", "postgres:17-alpine")
	container("redis", redisPort, 6379, "redis:7-alpine", "redis-server", "--appendonly", "yes", "--appendfsync", "always")
	container("nats", nats, 4222, "nats:2-alpine", "-js", "-sd", "/data")

	config, _ := json.Marshal(map[string]any{
		"max_request_seconds": maxSeconds,
		"providers": map[string]any{
			"first":  map[string]any{"type": "openai", "base_url": s.first.URL, "timeout_seconds": 1},
			"second": map[string]any{"type": "openai", "base_url": s.second.URL, "timeout_seconds": 1},
		},
		"models": map[string]any{"chat": map[string]any{"max_output_tokens": 1000, "targets": []any{
			map[string]any{"provider": "first", "model": "a", "input_usd_per_million": 1, "output_usd_per_million": 2},
			map[string]any{"provider": "second", "model": "b", "input_usd_per_million": 3, "output_usd_per_million": 4},
		}}},
	})
	file := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(file, config, 0o600)
	url := fmt.Sprintf("postgres://postgres:test@127.0.0.1:%d/postgres", postgres)
	s.env = append(s.env, "DATABASE_URL="+url, fmt.Sprintf("REDIS_URL=redis://127.0.0.1:%d/0", redisPort),
		fmt.Sprintf("NATS_URL=nats://127.0.0.1:%d", nats), "SETU_CONFIG="+file)
	s.run("go", "build", "-o", s.bin, "../cmd/setu")

	s.db, _ = pgxpool.New(context.Background(), url)
	t.Cleanup(s.db.Close)
	s.redis = redis.NewClient(&redis.Options{Addr: fmt.Sprintf("127.0.0.1:%d", redisPort)})
	s.eventually("the services to start", 30*time.Second, func() bool {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", nats))
		if err == nil {
			conn.Close()
		}
		return err == nil && s.db.Ping(context.Background()) == nil && s.redis.Ping(context.Background()).Err() == nil
	})
	for i := range s.gateways {
		s.address[i] = fmt.Sprintf("127.0.0.1:%d", freePort(t))
		s.startGateway(i)
	}
	t.Cleanup(func() {
		for _, g := range s.gateways {
			g.Process.Kill()
			g.Wait()
		}
		if t.Failed() {
			for i := range s.gateways {
				log, _ := os.ReadFile(filepath.Join(s.logs, fmt.Sprintf("%d.log", i)))
				t.Logf("end of the log of gateway %d:\n%s", i, log[max(0, len(log)-3000):])
			}
		}
	})
	s.ready()
	return s
}

func (s *system) startGateway(i int) {
	cmd := exec.Command(s.bin, "serve")
	cmd.Env = append(s.env, "SETU_ADDR="+s.address[i])
	if i == 0 {
		cmd.Env = append(cmd.Env, "SETU_ADMIN_KEY="+adminKey)
	}
	log, err := os.OpenFile(filepath.Join(s.logs, fmt.Sprintf("%d.log", i)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		s.t.Fatal(err)
	}
	defer log.Close()
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.gateways[i] = cmd
}

func (s *system) eventually(what string, limit time.Duration, ok func() bool) {
	s.t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if ok() {
			return
		}
	}
	s.t.Fatalf("waited %s for %s", limit, what)
}

func (s *system) ready() {
	s.t.Helper()
	s.eventually("both gateways to be ready", 30*time.Second, func() bool {
		for _, a := range s.address {
			r, err := http.Get("http://" + a + "/readyz")
			if err != nil {
				return false
			}
			r.Body.Close()
			if r.StatusCode != 200 {
				return false
			}
		}
		return true
	})
}

// fakeProvider answers like OpenAI. While down, it cuts every connection, also open streams.
type fakeProvider struct {
	*httptest.Server
	down  atomic.Bool
	delay atomic.Int64
}

func newProvider(t *testing.T) *fakeProvider {
	p := &fakeProvider{}
	p.delay.Store(int64(20 * time.Millisecond))
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream    bool
			MaxTokens int `json:"max_tokens"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		cut := func() {
			if p.down.Load() {
				panic(http.ErrAbortHandler)
			}
		}
		cut()
		time.Sleep(time.Duration(p.delay.Load()))
		cut()
		usage := fmt.Sprintf(`"usage":{"prompt_tokens":%d,"completion_tokens":%d}`, 1+rand.IntN(20), 1+rand.IntN(body.MaxTokens))
		if !body.Stream {
			fmt.Fprintf(w, `{"choices":[{"message":{"content":"hello"}}],%s}`, usage)
			return
		}
		for range 5 {
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
			cut()
		}
		fmt.Fprintf(w, "data: {\"choices\":[],%s}\n\ndata: [DONE]\n\n", usage)
	}))
	t.Cleanup(p.Close)
	return p
}

type result struct {
	id, provider, problem string
	code                  int
	complete              bool // the client got the whole reply
	input, output         int64
}

var client = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 500}}

func chat(address, key string, stream bool, maxTokens int) (r result) {
	body := fmt.Sprintf(`{"model":"chat","max_tokens":%d,"stream":%t,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"Hi"}]}`, maxTokens, stream)
	req, _ := http.NewRequest("POST", "http://"+address+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		r.problem = err.Error()
		return r
	}
	defer resp.Body.Close()
	r.code, r.id, r.provider = resp.StatusCode, resp.Header.Get("X-Request-Id"), resp.Header.Get("X-Setu-Provider")
	read := func(data []byte) {
		var m struct {
			Usage struct {
				Prompt     int64 `json:"prompt_tokens"`
				Completion int64 `json:"completion_tokens"`
			}
			Error struct{ Message string }
		}
		json.Unmarshal(data, &m)
		if m.Usage.Prompt > 0 {
			r.input, r.output = m.Usage.Prompt, m.Usage.Completion
		}
		if m.Error.Message != "" {
			r.problem = m.Error.Message
		}
	}
	if !stream || r.code != 200 {
		data, err := io.ReadAll(resp.Body)
		read(data)
		r.complete = err == nil && r.code == 200
		return r
	}
	for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
		data, _ := strings.CutPrefix(lines.Text(), "data: ")
		if data == "[DONE]" {
			r.complete = true
		}
		read([]byte(data))
	}
	return r
}

// traffic sends requests to both gateways, half of them streams, until stop is called.
func (s *system) traffic(key string, clients int) (stop func() []result) {
	var mu sync.Mutex
	var all []result
	var wg sync.WaitGroup
	var done atomic.Bool
	for c := range clients {
		wg.Go(func() {
			for i := c; !done.Load(); i++ {
				r := chat(s.address[i%2], key, i/2%2 == 0, 50)
				mu.Lock()
				all = append(all, r)
				mu.Unlock()
				if r.code != 200 {
					time.Sleep(20 * time.Millisecond)
				}
			}
		})
	}
	return func() []result { done.Store(true); wg.Wait(); return all }
}
