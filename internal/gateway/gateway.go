// Package gateway is the HTTP API: it checks the budget, picks a provider and relays the reply.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/pannagaperumal/setu/internal/budget"
	"github.com/pannagaperumal/setu/internal/config"
	"github.com/pannagaperumal/setu/internal/provider"
	"github.com/pannagaperumal/setu/internal/store"
	"github.com/pannagaperumal/setu/internal/usage"
	"github.com/pannagaperumal/setu/internal/usagepb"
)

// A token has at least one byte, so the size of a request limits its input tokens. This limit also
// keeps requests below the size where some providers raise their prices.
const maxBody = 256 << 10

type Gateway struct {
	config    *config.Config
	providers map[string]provider.Provider
	breakers  map[string]*breaker
	store     *store.Store
	budget    *budget.Budget
	usage     *usage.Pipeline
	auth      *auth
	requests  *prometheus.CounterVec
	attempts  *prometheus.CounterVec
	metrics   http.Handler
	adminKey  string
	suraksha  *Suraksha // nil if not used
}

// New makes a gateway. Without an admin key there is no admin panel, and without Suraksha no policy check.
func New(c *config.Config, s *store.Store, b *budget.Budget, u *usage.Pipeline, adminKey string, suraksha *Suraksha) *Gateway {
	g := &Gateway{
		config: c, adminKey: adminKey, suraksha: suraksha, store: s, budget: b, usage: u,
		providers: map[string]provider.Provider{}, breakers: map[string]*breaker{},
		auth: &auth{store: s, known: map[string]cachedUser{}},
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "setu_requests_total", Help: "Requests that reached a provider, by result."}, []string{"model", "status"}),
		attempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "setu_provider_attempts_total", Help: "Calls to providers, by result."}, []string{"provider", "result"}),
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(g.requests, g.attempts, prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "setu_unsent_usage_events", Help: "Usage events that NATS has not accepted yet."},
		func() float64 { return float64(u.Waiting()) }))
	for name, p := range c.Providers {
		b := &breaker{}
		g.providers[name], g.breakers[name] = provider.New(p), b
		registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "setu_provider_paused", Help: "1 while a provider is skipped because it keeps failing.",
			ConstLabels: prometheus.Labels{"provider": name}},
			func() float64 {
				if b.open() {
					return 1
				}
				return 0
			}))
	}
	g.metrics = promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	return g
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", g.withUser(g.chat))
	mux.HandleFunc("GET /v1/models", g.withUser(g.models))
	mux.HandleFunc("GET /v1/usage", g.withUser(g.monthlyUsage))
	mux.Handle("GET /metrics", g.metrics)
	if g.adminKey != "" {
		g.adminRoutes(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if !g.usage.Healthy() || g.budget.Redis.Ping(ctx).Err() != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	})
	return mux
}

func errorBody(kind, message string) []byte {
	data, _ := json.Marshal(map[string]any{"error": map[string]string{"type": kind, "message": message}})
	return data
}

func fail(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(errorBody(kind, message))
}

func reply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}

func (g *Gateway) withUser(next func(http.ResponseWriter, *http.Request, store.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			fail(w, http.StatusUnauthorized, "authentication_error", "send your key as: Authorization: Bearer <key>")
			return
		}
		user, err := g.auth.user(r.Context(), key)
		switch {
		case errors.Is(err, store.ErrNotFound):
			fail(w, http.StatusUnauthorized, "authentication_error", "this key is not valid")
		case err != nil:
			slog.Error("key could not be checked", "error", err)
			fail(w, http.StatusServiceUnavailable, "unavailable", "the key can't be checked right now")
		default:
			next(w, r, user)
		}
	}
}

func (g *Gateway) models(w http.ResponseWriter, _ *http.Request, _ store.User) {
	type model struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	list := []model{}
	for name := range g.config.Models {
		list = append(list, model{name, "model"})
	}
	slices.SortFunc(list, func(a, b model) int { return strings.Compare(a.ID, b.ID) })
	reply(w, map[string]any{"object": "list", "data": list})
}

func (g *Gateway) monthlyUsage(w http.ResponseWriter, r *http.Request, user store.User) {
	month := budget.Month(time.Now())
	list, err := g.store.UsageByModel(r.Context(), user.ID, month)
	if err != nil {
		slog.Error("usage could not be read", "error", err)
		fail(w, http.StatusServiceUnavailable, "unavailable", "usage can't be read right now")
		return
	}
	var cost float64
	for _, m := range list {
		cost += m.CostUSD
	}
	reply(w, map[string]any{
		"user": user.Name, "month": month.Format("2006-01"), "cost_usd": cost,
		"budget_usd": float64(user.BudgetNanos) / 1e9, "models": list,
	})
}

func (g *Gateway) chat(w http.ResponseWriter, r *http.Request, user store.User) {
	req, err := parse(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "the request is larger than 256 KB")
			return
		}
		fail(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	model, ok := g.config.Models[req.alias]
	if !ok {
		fail(w, http.StatusNotFound, "invalid_request_error", fmt.Sprintf("model %q does not exist", req.alias))
		return
	}
	if req.MaxTokens == 0 || req.MaxTokens > model.MaxOutputTokens {
		req.MaxTokens = model.MaxOutputTokens
	}
	var targets []config.Target
	var highest int64
	for _, t := range model.Targets {
		if g.providers[t.Provider].Supports(req.Request) {
			targets = append(targets, t)
			highest = max(highest, t.Cost(req.Size, req.MaxTokens))
		}
	}
	if len(targets) == 0 {
		fail(w, http.StatusBadRequest, "invalid_request_error", "this model does not support a field in the request")
		return
	}
	if !g.usage.Healthy() {
		fail(w, http.StatusServiceUnavailable, "unavailable", "usage can't be recorded right now")
		return
	}

	// The request finishes even if the client leaves. Only then does the provider say what it cost.
	limit := time.Duration(g.config.MaxRequestSeconds) * time.Second
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), limit)
	defer cancel()

	now := time.Now()
	event := &usagepb.UsageEvent{
		// Always our own ID. With an ID from the client, a repeated one would be free.
		RequestId: "req_" + strings.ToLower(rand.Text()), UserId: user.ID, Model: req.alias,
		CreatedAt: timestamppb.New(now), CostNanos: highest, Status: usagepb.Status_STATUS_LOST, Estimated: true,
	}
	w.Header().Set("X-Request-Id", event.RequestId)
	if g.suraksha != nil {
		ok, reason, err := g.suraksha.allows(ctx, event.RequestId, user.Name, req.alias, highest)
		if err != nil {
			slog.Error("Suraksha gave no usable answer, request refused", "request", event.RequestId, "error", err)
			fail(w, http.StatusServiceUnavailable, "unavailable", "the policy check can't be done right now")
			return
		}
		if !ok {
			fail(w, http.StatusForbidden, "blocked_by_policy", "not allowed: "+reason)
			return
		}
	}
	reserveCtx, cancelReserve := context.WithTimeout(ctx, 3*time.Second)
	err = g.budget.Reserve(reserveCtx, event, user.BudgetNanos, now.Add(limit+limit/2))
	cancelReserve()
	if errors.Is(err, budget.ErrExceeded) {
		fail(w, http.StatusPaymentRequired, "budget_exceeded",
			fmt.Sprintf("this request could cost up to $%.6f, which is more than what is left of the monthly budget", float64(highest)/1e9))
		return
	}
	if err != nil {
		slog.Error("budget could not be reserved", "error", err)
		// Redis may have made the reservation although its answer was lost. This releases it.
		event.CostNanos, event.Status = 0, usagepb.Status_STATUS_FAILED
		g.usage.Record(event)
		fail(w, http.StatusServiceUnavailable, "unavailable", "the budget can't be checked right now")
		return
	}

	event.CostNanos, event.Status = 0, usagepb.Status_STATUS_FAILED
	defer func() {
		g.requests.WithLabelValues(event.Model, strings.ToLower(strings.TrimPrefix(event.Status.String(), "STATUS_"))).Inc()
		g.usage.Record(event)
	}()

	a, err := g.firstReply(ctx, targets, req.Request)
	if err != nil {
		var refused *provider.Error
		if errors.As(err, &refused) && refused.ClientFault() {
			fail(w, refused.Status, "invalid_request_error", refused.Message)
			return
		}
		slog.Error("no provider answered", "request", event.RequestId, "model", req.alias, "error", err)
		fail(w, http.StatusBadGateway, "provider_error", "no provider could answer, try again later")
		return
	}
	defer a.close()
	event.Provider, event.ProviderModel = a.target.Provider, a.target.Model
	w.Header().Set("X-Setu-Provider", a.target.Provider)

	err = relay(w, a, req)
	u := a.reply.Usage()
	event.Status = usagepb.Status_STATUS_OK
	if err != nil {
		event.Status = usagepb.Status_STATUS_INTERRUPTED
		g.report(a.target.Provider, false)
		slog.Warn("provider stopped in the middle of a reply", "request", event.RequestId, "provider", a.target.Provider, "error", err)
	}
	event.InputTokens, event.OutputTokens, event.Estimated = u.Input, u.Output, !u.Exact
	event.CostNanos = a.target.Cost(u.Input, u.Output)
	if event.Estimated {
		event.CostNanos = min(event.CostNanos, highest)
	}
}

// attempt is a reply that has started: its first piece is here.
type attempt struct {
	target config.Target
	reply  provider.Reply
	first  []byte
	timer  *time.Timer
	wait   time.Duration
	cancel context.CancelCauseFunc
}

func (a *attempt) close() {
	a.timer.Stop()
	a.reply.Close()
	a.cancel(nil)
}

func (a *attempt) recv() ([]byte, error) {
	a.timer.Reset(a.wait)
	return a.reply.Recv()
}

func (g *Gateway) report(name string, ok bool) {
	g.breakers[name].report(ok, time.Now())
	result := "ok"
	if !ok {
		result = "failed"
	}
	g.attempts.WithLabelValues(name, result).Inc()
}

// firstReply tries the targets in order, twice. It can switch provider until the first piece of a
// reply arrives. After that the client already has a part of it, and another model would write
// something else.
func (g *Gateway) firstReply(ctx context.Context, targets []config.Target, req provider.Request) (*attempt, error) {
	err := errors.New("all providers are paused after repeated failures")
	for round := range 2 {
		if round > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
		for _, t := range targets {
			if !g.breakers[t.Provider].allow(time.Now()) {
				continue
			}
			var a *attempt
			a, err = g.try(ctx, t, req)
			if err == nil {
				g.report(t.Provider, true)
				return a, nil
			}
			var refused *provider.Error
			if errors.As(err, &refused) && refused.ClientFault() {
				g.report(t.Provider, true) // the provider works, the request is wrong
				return nil, err
			}
			g.report(t.Provider, false)
			slog.Warn("provider failed", "provider", t.Provider, "model", t.Model, "error", err)
		}
	}
	return nil, err
}

func (g *Gateway) try(ctx context.Context, t config.Target, req provider.Request) (*attempt, error) {
	wait := time.Duration(g.config.Providers[t.Provider].TimeoutSeconds) * time.Second
	ctx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(wait, func() { cancel(fmt.Errorf("no answer for %s", wait)) })
	req.Model = t.Model
	reply, err := g.providers[t.Provider].Send(ctx, req)
	if err == nil {
		a := &attempt{target: t, reply: reply, timer: timer, wait: wait, cancel: cancel}
		if a.first, err = a.recv(); err == nil {
			return a, nil
		}
		reply.Close()
	}
	timer.Stop()
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	cancel(nil)
	return nil, err
}

// relay sends the reply to the client. Its error is about the provider: if only the client is
// gone, relay still reads the rest, to learn the exact usage.
func relay(w http.ResponseWriter, a *attempt, req *chatRequest) error {
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		w.Write(a.first)
		return nil
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	control := http.NewResponseController(w)
	defer control.SetWriteDeadline(time.Time{}) // the connection may serve another request
	gone := false
	send := func(data []byte) {
		if gone {
			return
		}
		control.SetWriteDeadline(time.Now().Add(30 * time.Second)) // a client that reads nothing counts as gone
		_, err := fmt.Fprintf(w, "data: %s\n\n", data)
		if err == nil {
			err = control.Flush()
		}
		gone = err != nil
	}
	data, err := a.first, error(nil)
	for ; err == nil; data, err = a.recv() {
		if req.includeUsage || !onlyUsage(data) {
			send(data)
		}
	}
	if !errors.Is(err, io.EOF) {
		send(errorBody("provider_error", "the provider stopped in the middle of the reply"))
		return err
	}
	send([]byte("[DONE]"))
	return nil
}

// onlyUsage finds the extra last chunk that the gateway asks for. Clients that did not ask may not expect it.
func onlyUsage(data []byte) bool {
	var c struct {
		Choices []json.RawMessage
		Usage   json.RawMessage
	}
	return json.Unmarshal(data, &c) == nil && len(c.Choices) == 0 && len(c.Usage) > 0
}
