package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSuraksha(t *testing.T) {
	if s, err := NewSuraksha("", ""); s != nil || err != nil {
		t.Error("without an address the check must be off")
	}
	if _, err := NewSuraksha("http://x", ""); err == nil {
		t.Error("an address without a key must be an error")
	}
	for _, c := range []struct {
		status    int
		body      string
		ok, fails bool
	}{
		{200, `{"decision":"ALLOW"}`, true, false},
		{200, `{"decision":"BLOCK","reason":"no"}`, false, false},
		{200, `{"decision":"REVIEW","reason":"ask"}`, false, false},
		{200, `{"decision":"allow"}`, false, true},
		{200, `{}`, false, true},
		{200, `not json`, false, true},
		{401, `{"decision":"ALLOW"}`, false, true},
		{503, ``, false, true},
		{302, `{"decision":"ALLOW"}`, false, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var got struct {
				Session string `json:"session_id"`
				Tool    string `json:"tool_name"`
				Args    struct {
					User, Model string
					Cost        float64 `json:"max_cost_usd"`
				}
			}
			json.NewDecoder(r.Body).Decode(&got)
			if r.URL.Path != "/api/v1/evaluate" || r.Header.Get("X-API-Key") != "k" || got.Session != "req_1" ||
				got.Tool != "llm_chat" || got.Args.User != "maya" || got.Args.Model != "claude" || got.Args.Cost != 0.5 {
				t.Errorf("wrong question: %s %+v", r.URL.Path, got)
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		s, _ := NewSuraksha(server.URL+"/", "k")
		ok, _, err := s.allows(t.Context(), "req_1", "maya", "claude", 5e8)
		if ok != c.ok || (err != nil) != c.fails {
			t.Errorf("%d %s: ok=%v err=%v", c.status, c.body, ok, err)
		}
		server.Close()
		if ok, _, err := s.allows(t.Context(), "req_1", "maya", "claude", 5e8); ok || err == nil {
			t.Error("a server that is down must not allow anything")
		}
	}
}
