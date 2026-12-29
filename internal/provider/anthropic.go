package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"

	"github.com/pannagaperumal/setu/internal/config"
)

type claude struct{ client anthropic.Client }

func newAnthropic(p config.Provider) Provider {
	options := []option.RequestOption{option.WithAPIKey(p.APIKey), option.WithMaxRetries(0)} // the gateway retries
	if p.BaseURL != "" {
		options = append(options, option.WithBaseURL(p.BaseURL))
	}
	return &claude{anthropic.NewClient(options...)}
}

// Fields that are translated, or that can be left out without changing what the client gets.
// Claude refuses temperature and top_p, so they are dropped.
var claudeFields = map[string]bool{
	"model": true, "messages": true, "stream": true, "stream_options": true, "max_tokens": true,
	"max_completion_tokens": true, "stop": true, "n": true, "user": true, "temperature": true, "top_p": true,
}

func (c *claude) Supports(r Request) bool {
	for name := range r.Fields {
		if !claudeFields[name] {
			return false
		}
	}
	_, err := claudeParams(r)
	return err == nil
}

var errNotTranslatable = errors.New("can't be translated for Claude")

func claudeParams(r Request) (anthropic.MessageNewParams, error) {
	params := anthropic.MessageNewParams{Model: r.Model, MaxTokens: r.MaxTokens}
	var messages []struct {
		Role    string
		Content json.RawMessage
	}
	if err := json.Unmarshal(r.Fields["messages"], &messages); err != nil {
		return params, err
	}
	for _, m := range messages {
		text, ok := Text(m.Content)
		if !ok {
			return params, errNotTranslatable
		}
		switch m.Role {
		case "system", "developer":
			params.System = append(params.System, anthropic.TextBlockParam{Text: text})
		case "user":
			params.Messages = append(params.Messages, anthropic.NewUserMessage(anthropic.NewTextBlock(text)))
		case "assistant":
			params.Messages = append(params.Messages, anthropic.NewAssistantMessage(anthropic.NewTextBlock(text)))
		default:
			return params, errNotTranslatable
		}
	}
	if stop := r.Fields["stop"]; len(stop) > 0 && string(stop) != "null" {
		var one string
		if json.Unmarshal(stop, &one) == nil {
			params.StopSequences = []string{one}
		} else if err := json.Unmarshal(stop, &params.StopSequences); err != nil {
			return params, err
		}
	}
	return params, nil
}

// Text returns the text of a message. ok is false if it holds anything else, such as an image.
func Text(content json.RawMessage) (text string, ok bool) {
	if json.Unmarshal(content, &text) == nil && string(content) != "null" {
		return text, true
	}
	var parts []struct{ Type, Text string }
	if json.Unmarshal(content, &parts) != nil || len(parts) == 0 {
		return "", false
	}
	for _, p := range parts {
		if p.Type != "text" {
			return "", false
		}
		text += p.Text
	}
	return text, true
}

// Send always streams, because a long reply without a stream can hit a timeout.
func (c *claude) Send(ctx context.Context, r Request) (Reply, error) {
	params, err := claudeParams(r)
	if err != nil {
		return nil, err
	}
	stream := c.client.Messages.NewStreaming(ctx, params)
	if err := stream.Err(); err != nil {
		stream.Close()
		return nil, claudeError(err)
	}
	return &claudeReply{stream: stream, request: r, created: time.Now().Unix(), usage: Usage{Input: tokens(r.Size)}}, nil
}

func claudeError(err error) error {
	var e *anthropic.Error
	if errors.As(err, &e) && e.StatusCode >= 300 {
		return &Error{e.StatusCode, e.Error()}
	}
	return err
}

type claudeReply struct {
	stream  *ssestream.Stream[anthropic.MessageStreamEventUnion]
	request Request
	id      string
	created int64
	finish  string
	text    strings.Builder
	usage   Usage
	done    bool
}

type object = map[string]any

func (r *claudeReply) chunk(delta object, finish any) []byte {
	data, _ := json.Marshal(object{
		"id": r.id, "object": "chat.completion.chunk", "created": r.created, "model": r.request.Model,
		"choices": []object{{"index": 0, "delta": delta, "finish_reason": finish}},
	})
	return data
}

func (r *claudeReply) Recv() ([]byte, error) {
	if r.done {
		return nil, io.EOF
	}
	for r.stream.Next() {
		switch e := r.stream.Current().AsAny().(type) {
		case anthropic.MessageStartEvent:
			r.id = e.Message.ID
			u := e.Message.Usage
			r.usage.Input = u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
			if r.request.Stream {
				return r.chunk(object{"role": "assistant", "content": ""}, nil), nil
			}
		case anthropic.ContentBlockDeltaEvent:
			if d, ok := e.Delta.AsAny().(anthropic.TextDelta); ok {
				r.text.WriteString(d.Text)
				if r.request.Stream {
					return r.chunk(object{"content": d.Text}, nil), nil
				}
			}
		case anthropic.MessageDeltaEvent:
			r.usage.Output, r.usage.Exact = e.Usage.OutputTokens, true
			switch e.Delta.StopReason {
			case "max_tokens":
				r.finish = "length"
			case "refusal":
				r.finish = "content_filter"
			default:
				r.finish = "stop"
			}
		case anthropic.MessageStopEvent:
			r.done = true
			if r.request.Stream {
				return r.chunk(object{}, r.finish), nil
			}
			return json.Marshal(object{
				"id": r.id, "object": "chat.completion", "created": r.created, "model": r.request.Model,
				"choices": []object{{
					"index": 0, "finish_reason": r.finish,
					"message": object{"role": "assistant", "content": r.text.String()},
				}},
				"usage": object{
					"prompt_tokens": r.usage.Input, "completion_tokens": r.usage.Output,
					"total_tokens": r.usage.Input + r.usage.Output,
				},
			})
		}
	}
	if err := r.stream.Err(); err != nil {
		return nil, claudeError(err)
	}
	return nil, io.ErrUnexpectedEOF // a complete stream ends with message_stop
}

func (r *claudeReply) Usage() Usage {
	u := r.usage
	if !u.Exact {
		u.Output = tokens(int64(r.text.Len()))
	}
	return u
}

func (r *claudeReply) Close() { r.stream.Close() }
