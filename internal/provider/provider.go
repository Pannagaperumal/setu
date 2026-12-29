// Package provider talks to the model providers. Every reply comes back in OpenAI's format.
package provider

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/pannagaperumal/setu/internal/config"
)

type Request struct {
	Fields    map[string]json.RawMessage // the client's request, already checked
	Model     string                     // the provider's name for the model
	MaxTokens int64
	Stream    bool
	Size      int64 // bytes of the client's request
}

type Usage struct {
	Input, Output int64
	Exact         bool // reported by the provider, not estimated
}

type Provider interface {
	// Supports reports whether the provider can handle the fields of the request.
	Supports(Request) bool
	// Send starts a request. The reply must be closed.
	Send(context.Context, Request) (Reply, error)
}

// Reply is a stream of JSON chunks, or a single JSON body if the request was not for a stream.
type Reply interface {
	// Recv returns io.EOF only after a complete reply.
	Recv() ([]byte, error)
	Usage() Usage
	Close()
}

// Error is an answer from the provider that is not a success.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("provider answered %d: %s", e.Status, e.Message) }

// ClientFault reports whether the request itself is wrong, so another provider would refuse it too.
func (e *Error) ClientFault() bool { return e.Status == 400 || e.Status == 413 || e.Status == 422 }

func New(p config.Provider) Provider {
	if p.Type == "anthropic" {
		return newAnthropic(p)
	}
	return &openAI{p}
}

// tokens estimates how many tokens a text has, on the high side: English has about 4 bytes per token.
func tokens(bytes int64) int64 { return (bytes + 2) / 3 }
