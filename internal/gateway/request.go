package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/pannagaperumal/setu/internal/provider"
)

// Fields that clients may send. Others are refused, because some of them change the price
// (such as service_tier) and would break the budget.
var allowed = map[string]bool{
	"model": true, "messages": true, "stream": true, "stream_options": true, "max_tokens": true,
	"max_completion_tokens": true, "temperature": true, "top_p": true, "stop": true, "seed": true, "n": true,
	"frequency_penalty": true, "presence_penalty": true, "response_format": true, "tools": true, "tool_choice": true,
	"parallel_tool_calls": true, "reasoning_effort": true, "user": true,
}

type chatRequest struct {
	provider.Request
	alias        string // the model name the client used
	includeUsage bool
}

func parse(body io.Reader) (*chatRequest, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	r := &chatRequest{}
	r.Size = int64(len(data))
	if err := json.Unmarshal(data, &r.Fields); err != nil {
		return nil, errors.New("the body must be a JSON object")
	}
	for name := range r.Fields {
		if !allowed[name] {
			return nil, fmt.Errorf("field %q is not supported", name)
		}
	}
	var f struct {
		Model    string
		Stream   bool
		N        *int
		Messages []struct{ Content json.RawMessage }

		MaxTokens           *int64 `json:"max_tokens"`
		MaxCompletionTokens *int64 `json:"max_completion_tokens"`
		StreamOptions       *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("a field has the wrong type: %w", err)
	}
	if len(f.Messages) == 0 {
		return nil, errors.New("messages is missing")
	}
	for _, m := range f.Messages {
		if len(m.Content) == 0 || string(m.Content) == "null" {
			continue // an assistant message with only tool calls
		}
		// The price of an image can't be known before the request, so it can't be reserved.
		if _, ok := provider.Text(m.Content); !ok {
			return nil, errors.New("only text messages are supported")
		}
	}
	if f.N != nil && *f.N != 1 {
		return nil, errors.New("n must be 1")
	}
	for _, limit := range []*int64{f.MaxTokens, f.MaxCompletionTokens} {
		if limit != nil {
			if *limit < 1 {
				return nil, errors.New("max_tokens must be at least 1")
			}
			r.MaxTokens = *limit
		}
	}
	r.alias, r.Stream = f.Model, f.Stream
	r.includeUsage = f.StreamOptions != nil && f.StreamOptions.IncludeUsage
	return r, nil
}
