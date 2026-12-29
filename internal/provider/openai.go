package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"

	"github.com/pannagaperumal/setu/internal/config"
)

const maxReply = 32 << 20

// openAI works with OpenAI and every server that copies its API, such as llama.cpp.
type openAI struct{ config.Provider }

var client = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 256 // the default of 2 opens a new connection for nearly every request
	// Never send the API key to another address.
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}()

func (p *openAI) Supports(Request) bool { return true }

func (p *openAI) Send(ctx context.Context, r Request) (Reply, error) {
	fields := maps.Clone(r.Fields)
	delete(fields, "max_tokens")
	delete(fields, "max_completion_tokens")
	delete(fields, "stream_options")
	set := func(name string, value any) { fields[name], _ = json.Marshal(value) }
	set("model", r.Model)
	set(p.MaxTokensField, r.MaxTokens)
	if r.Stream {
		set("stream_options", map[string]bool{"include_usage": true})
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		var e struct{ Error struct{ Message string } }
		if json.Unmarshal(text, &e) == nil && e.Error.Message != "" {
			text = []byte(e.Error.Message)
		}
		return nil, &Error{resp.StatusCode, string(text)}
	}
	return &openAIReply{body: resp.Body, lines: bufio.NewReader(resp.Body), stream: r.Stream, size: r.Size}, nil
}

type openAIReply struct {
	body   io.ReadCloser
	lines  *bufio.Reader
	stream bool
	done   bool
	size   int64 // bytes of the request
	text   int64 // bytes of the reply
	usage  *Usage
}

type openAIUsage struct {
	Usage *struct {
		Prompt     int64 `json:"prompt_tokens"`
		Completion int64 `json:"completion_tokens"`
	}
	Choices []struct{ Delta, Message openAIText }
	Error   json.RawMessage
}

type openAIText struct {
	Content   string
	Reasoning string          `json:"reasoning_content"`
	ToolCalls json.RawMessage `json:"tool_calls"`
}

func (r *openAIReply) read(data []byte) (openAIUsage, error) {
	var u openAIUsage
	if err := json.Unmarshal(data, &u); err != nil {
		return u, fmt.Errorf("unreadable reply: %w", err)
	}
	if len(u.Error) > 0 && string(u.Error) != "null" {
		return u, fmt.Errorf("provider reported an error in its reply: %.300s", u.Error)
	}
	if u.Usage != nil {
		r.usage = &Usage{u.Usage.Prompt, u.Usage.Completion, true}
	}
	for _, c := range u.Choices {
		for _, t := range []openAIText{c.Delta, c.Message} {
			r.text += int64(len(t.Content) + len(t.Reasoning) + len(t.ToolCalls))
		}
	}
	return u, nil
}

func (r *openAIReply) Recv() ([]byte, error) {
	if r.done {
		return nil, io.EOF
	}
	if !r.stream {
		data, err := io.ReadAll(io.LimitReader(r.body, maxReply))
		if err != nil {
			return nil, err
		}
		if _, err := r.read(data); err != nil {
			return nil, err
		}
		r.done = true
		return data, nil
	}
	for {
		line, err := r.lines.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF // a complete stream ends with [DONE]
			}
			return nil, err
		}
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if string(data) == "[DONE]" {
			r.done = true
			return nil, io.EOF
		}
		if _, err := r.read(data); err != nil {
			return nil, err
		}
		return data, nil
	}
}

func (r *openAIReply) Usage() Usage {
	if r.usage != nil {
		return *r.usage
	}
	return Usage{Input: tokens(r.size), Output: tokens(r.text)}
}

func (r *openAIReply) Close() { r.body.Close() }
