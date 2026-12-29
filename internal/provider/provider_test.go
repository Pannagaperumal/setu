package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pannagaperumal/setu/internal/config"
)

func request(t *testing.T, body string, stream bool) Request {
	t.Helper()
	r := Request{Model: "m", MaxTokens: 50, Stream: stream, Size: int64(len(body))}
	if err := json.Unmarshal([]byte(body), &r.Fields); err != nil {
		t.Fatal(err)
	}
	return r
}

func serve(t *testing.T, kind string, handler http.HandlerFunc) Provider {
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	return New(config.Provider{Type: kind, BaseURL: s.URL, APIKey: "secret", MaxTokensField: "max_completion_tokens"})
}

func collect(t *testing.T, r Reply) (chunks []string, err error) {
	defer r.Close()
	for {
		data, err := r.Recv()
		if err != nil {
			return chunks, err
		}
		chunks = append(chunks, string(data))
	}
}

const hello = `{"model":"alias","max_tokens":9,"temperature":0.5,"messages":[
	{"role":"system","content":"Be brief"},{"role":"user","content":[{"type":"text","text":"Hi"}]}],"stop":"END"}`

func TestOpenAI(t *testing.T) {
	var sent map[string]any
	end := "data: [DONE]\n\n"
	p := serve(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("the key was not sent")
		}
		sent = nil
		json.NewDecoder(r.Body).Decode(&sent)
		if sent["stream"] == nil {
			io.WriteString(w, `{"choices":[{"message":{"content":"Hello"}}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
			return
		}
		io.WriteString(w, ": comment\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n")
		if end != "" {
			io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2}}\n\n"+end)
		}
	})
	reply, err := p.Send(context.Background(), request(t, hello, false))
	if err != nil {
		t.Fatal(err)
	}
	if chunks, err := collect(t, reply); len(chunks) != 1 || err != io.EOF || reply.Usage() != (Usage{7, 2, true}) {
		t.Errorf("got %v %v %+v", chunks, err, reply.Usage())
	}
	if sent["model"] != "m" || sent["max_completion_tokens"] != 50.0 || sent["max_tokens"] != nil {
		t.Errorf("sent %v", sent)
	}

	stream := strings.Replace(hello, "{", `{"stream":true,`, 1)
	reply, _ = p.Send(context.Background(), request(t, stream, true))
	if chunks, err := collect(t, reply); len(chunks) != 2 || err != io.EOF || !reply.Usage().Exact {
		t.Errorf("got %v %v %+v", chunks, err, reply.Usage())
	}
	end = ""
	reply, _ = p.Send(context.Background(), request(t, stream, true))
	if _, err := collect(t, reply); err == io.EOF || reply.Usage().Exact || reply.Usage().Output != tokens(5) {
		t.Errorf("a stream that is cut off must be an error with estimated usage: %v %+v", err, reply.Usage())
	}
}

func TestClaude(t *testing.T) {
	var sent map[string]any
	stop := "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	p := serve(t, "anthropic", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("wrong address or key", r.URL.Path)
		}
		sent = nil
		json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":11,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}

`)
		if stop != "" {
			io.WriteString(w, `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":42}}

`+stop)
		}
	})
	reply, err := p.Send(context.Background(), request(t, hello, false))
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := collect(t, reply)
	if err != io.EOF || len(chunks) != 1 || !strings.Contains(chunks[0], `"content":"Hello"`) ||
		!strings.Contains(chunks[0], `"finish_reason":"length"`) || reply.Usage() != (Usage{11, 42, true}) {
		t.Errorf("got %v %v %+v", chunks, err, reply.Usage())
	}
	if sent["temperature"] != nil || sent["max_tokens"] != 50.0 || len(sent["messages"].([]any)) != 1 || sent["system"] == nil || sent["stop_sequences"] == nil {
		t.Errorf("sent %v", sent)
	}
	reply, _ = p.Send(context.Background(), request(t, hello, true))
	if chunks, err := collect(t, reply); err != io.EOF || len(chunks) != 4 {
		t.Errorf("got %v %v", chunks, err)
	}
	stop = ""
	reply, _ = p.Send(context.Background(), request(t, hello, true))
	if _, err := collect(t, reply); err == io.EOF || reply.Usage() != (Usage{11, tokens(5), false}) {
		t.Errorf("a stream that is cut off must be an error with estimated usage: %v %+v", err, reply.Usage())
	}
	if p.Supports(request(t, `{"messages":[{"role":"user","content":"x"}],"tools":[]}`, false)) {
		t.Error("tools are not translated, so they must not be dropped silently")
	}
}

func TestProviderErrors(t *testing.T) {
	for _, kind := range []string{"openai", "anthropic"} {
		status := 400
		p := serve(t, kind, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			io.WriteString(w, `{"type":"error","error":{"type":"x","message":"bad thing"}}`)
		})
		for _, s := range []int{400, 401, 429, 500} {
			status = s
			_, err := p.Send(context.Background(), request(t, hello, true))
			var e *Error
			if !errors.As(err, &e) || e.Status != s || e.ClientFault() != (s == 400) || !strings.Contains(e.Message, "bad thing") {
				t.Errorf("%s %d: %v", kind, s, err)
			}
		}
	}
}
