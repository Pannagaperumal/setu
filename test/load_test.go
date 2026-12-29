//go:build e2e

package test

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLoad measures what the gateway adds: the same requests go to the provider directly, then through it.
func TestLoad(t *testing.T) {
	s := start(t)
	user := s.run(s.bin, "keys", "create", "-user", "load", "-budget", "100000")
	direct := func() bool {
		body := `{"model":"a","max_tokens":50,"messages":[{"role":"user","content":"Hi"}]}`
		r, err := client.Post(s.first.URL+"/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			return false
		}
		defer r.Body.Close()
		return r.StatusCode == http.StatusOK
	}
	through := func() bool { return chat(s.address[0], user, false, 50).complete }
	measure := func(name string, clients int, send func() bool) {
		const length = 8 * time.Second
		var mu sync.Mutex
		var times []time.Duration
		var wg sync.WaitGroup
		end := time.Now().Add(length)
		for range clients {
			wg.Go(func() {
				for time.Now().Before(end) {
					begin := time.Now()
					ok, took := send(), time.Since(begin)
					mu.Lock()
					times = append(times, took)
					mu.Unlock()
					if !ok {
						t.Error("request failed")
						return
					}
				}
			})
		}
		wg.Wait()
		slices.Sort(times)
		at := func(p float64) time.Duration {
			return times[int(p*float64(len(times)-1))].Round(100 * time.Microsecond)
		}
		t.Logf("%-8s %4d clients: %6.0f requests/s, p50 %v, p95 %v, p99 %v", name, clients, float64(len(times))/length.Seconds(), at(.5), at(.95), at(.99))
	}
	for _, clients := range []int{50, 400} {
		measure("direct", clients, direct)
		measure("gateway", clients, through)
	}
	s.settled("load")
}
