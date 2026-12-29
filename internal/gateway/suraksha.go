package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Suraksha asks a Suraksha server whether a user may send a request. It is optional: a gateway
// without it allows everything the budget allows.
type Suraksha struct{ url, key string }

func NewSuraksha(url, key string) (*Suraksha, error) {
	if url == "" {
		return nil, nil
	}
	if key == "" {
		return nil, errors.New("SURAKSHA_URL is set, but SURAKSHA_API_KEY is not")
	}
	return &Suraksha{strings.TrimRight(url, "/"), key}, nil
}

var surakshaClient = &http.Client{
	Timeout: 5 * time.Second,
	// Never send the key to another address.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// allows returns the reason if the request is refused. An error means that there is no usable
// answer, and then the request must not run.
func (s *Suraksha) allows(ctx context.Context, requestID, user, model string, maxCostNanos int64) (ok bool, reason string, err error) {
	body, err := json.Marshal(map[string]any{
		"agent_id": user, "session_id": requestID, "tool_name": "llm_chat",
		"args": map[string]any{"user": user, "model": model, "max_cost_usd": float64(maxCostNanos) / 1e9},
	})
	if err != nil {
		return false, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+"/api/v1/evaluate", bytes.NewReader(body))
	if err != nil {
		return false, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", s.key)
	resp, err := surakshaClient.Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, "", fmt.Errorf("Suraksha answered %d", resp.StatusCode)
	}
	var answer struct{ Decision, Reason string }
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 64<<10)).Decode(&answer); err != nil {
		return false, "", err
	}
	switch answer.Decision {
	case "ALLOW":
		return true, "", nil
	case "BLOCK":
		return false, answer.Reason, nil
	case "REVIEW":
		// shortcut: a chat does not wait for a person, poll the review here if approvals are ever needed.
		return false, answer.Reason + " (needs approval by a person, which Setu does not wait for)", nil
	}
	return false, "", fmt.Errorf("Suraksha answered with an unknown decision %q", answer.Decision)
}
