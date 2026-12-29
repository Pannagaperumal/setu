// Package config reads the providers and models from a JSON file.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
)

type Config struct {
	Providers map[string]Provider `json:"providers"`
	Models    map[string]Model    `json:"models"`
	// A request may not run longer than this, whatever happens.
	MaxRequestSeconds int `json:"max_request_seconds"`
}

type Provider struct {
	Type           string `json:"type"` // "openai" (any compatible server) or "anthropic"
	BaseURL        string `json:"base_url"`
	APIKeyEnv      string `json:"api_key_env"`      // name of the environment variable with the key
	TimeoutSeconds int    `json:"timeout_seconds"`  // longest wait for the next piece of a reply
	MaxTokensField string `json:"max_tokens_field"` // newer OpenAI models need "max_completion_tokens"
	APIKey         string `json:"-"`
}

type Model struct {
	MaxOutputTokens int64    `json:"max_output_tokens"`
	Targets         []Target `json:"targets"` // tried in this order
}

type Target struct {
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	InputPerMillion  float64 `json:"input_usd_per_million"`
	OutputPerMillion float64 `json:"output_usd_per_million"`
}

// Cost returns the price in billionths of a dollar. A dollar per million tokens is 1000 of them per token.
func (t Target) Cost(inputTokens, outputTokens int64) int64 {
	return inputTokens*int64(math.Ceil(t.InputPerMillion*1000)) + outputTokens*int64(math.Ceil(t.OutputPerMillion*1000))
}

// Load reads the file. Targets whose API key is not set are left out, and so are models without targets.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := Config{MaxRequestSeconds: 600}
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.MaxRequestSeconds <= 0 {
		return nil, errors.New("max_request_seconds must be positive")
	}

	for name, p := range c.Providers {
		if p.Type != "openai" && p.Type != "anthropic" {
			return nil, fmt.Errorf("provider %s: type must be openai or anthropic", name)
		}
		if p.Type == "openai" && p.BaseURL == "" {
			return nil, fmt.Errorf("provider %s: base_url is missing", name)
		}
		if p.TimeoutSeconds <= 0 {
			p.TimeoutSeconds = 60
		}
		if p.MaxTokensField == "" {
			p.MaxTokensField = "max_tokens"
		}
		if p.APIKeyEnv != "" {
			p.APIKey = os.Getenv(p.APIKeyEnv)
		}
		c.Providers[name] = p
	}
	for name, m := range c.Models {
		if m.MaxOutputTokens <= 0 {
			return nil, fmt.Errorf("model %s: max_output_tokens must be positive", name)
		}
		var usable []Target
		for _, t := range m.Targets {
			p, ok := c.Providers[t.Provider]
			if !ok {
				return nil, fmt.Errorf("model %s: unknown provider %q", name, t.Provider)
			}
			if t.InputPerMillion < 0 || t.OutputPerMillion < 0 {
				return nil, fmt.Errorf("model %s: a price can't be negative", name)
			}
			if p.APIKeyEnv != "" && p.APIKey == "" {
				slog.Warn("target left out, its API key is not set", "model", name, "provider", t.Provider, "variable", p.APIKeyEnv)
				continue
			}
			usable = append(usable, t)
		}
		if len(usable) == 0 {
			slog.Warn("model is not available, it has no usable target", "model", name)
			delete(c.Models, name)
			continue
		}
		m.Targets = usable
		c.Models[name] = m
	}
	if len(c.Models) == 0 {
		return nil, errors.New("no model can be used, check the config file and the API keys")
	}
	return &c, nil
}
