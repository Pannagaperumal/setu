package gateway

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	for body, want := range map[string]string{
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`:                                                    "",
		`{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[]},{"role":"tool","content":"1"}]}`: "",
		`{"model":"m","messages":[]}`: "messages",
		`[]`:                          "JSON object",
		`{"model":"m","messages":[{"content":[{"type":"image_url"}]}]}`:     "text",
		`{"model":"m","messages":[{"content":"x"}],"n":5}`:                  "n must be 1",
		`{"model":"m","messages":[{"content":"x"}],"max_tokens":-1}`:        "max_tokens",
		`{"model":"m","messages":[{"content":"x"}],"service_tier":"fast"}`:  "service_tier",
		`{"model":"m","messages":[{"content":"x"}],"stream":"yes"}`:         "wrong type",
		`{"model":"m","messages":[{"content":"x"}],"MAX_TOKENS":999999999}`: "MAX_TOKENS",
	} {
		_, err := parse(strings.NewReader(body))
		if (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestBreaker(t *testing.T) {
	b, now := &breaker{}, time.Now()
	for range breakAfter {
		if !b.allow(now) {
			t.Fatal("paused too early")
		}
		b.report(false, now)
	}
	if b.allow(now) {
		t.Error("must pause after repeated failures")
	}
	later := now.Add(breakFor + time.Second)
	if !b.allow(later) || b.allow(later) {
		t.Error("after the pause, exactly one request may test the provider")
	}
	b.report(true, later)
	if !b.allow(later) || b.open() {
		t.Error("a success must end the pause")
	}
}
