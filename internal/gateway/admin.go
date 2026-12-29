package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pannagaperumal/setu/internal/budget"
	"github.com/pannagaperumal/setu/internal/store"
)

//go:embed admin
var adminFiles embed.FS

func (g *Gateway) adminRoutes(mux *http.ServeMux) {
	files := http.FileServerFS(adminFiles)
	mux.HandleFunc("GET /admin/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src data:; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /admin/api/overview", g.admin(g.adminOverview))
	mux.HandleFunc("GET /admin/api/users", g.admin(g.adminUsers))
	mux.HandleFunc("POST /admin/api/users", g.admin(g.adminCreateUser))
	mux.HandleFunc("PUT /admin/api/users/{id}/budget", g.admin(g.adminSetBudget))
	mux.HandleFunc("POST /admin/api/users/{id}/keys", g.admin(g.adminAddKey))
	mux.HandleFunc("DELETE /admin/api/keys/{prefix}", g.admin(g.adminRevokeKey))
	mux.HandleFunc("GET /admin/api/requests", g.admin(g.adminRequests))
}

// badInput is an error that the admin can fix.
type badInput string

func (e badInput) Error() string { return string(e) }

// admin checks the admin key and turns the result into JSON. The key is a header and not a
// cookie, so another website can't use the admin's session.
func (g *Gateway) admin(next func(*http.Request) (any, error)) http.HandlerFunc {
	want := sha256.Sum256([]byte("Bearer " + g.adminKey))
	return func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			fail(w, http.StatusUnauthorized, "authentication_error", "this admin key is not valid")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		w.Header().Set("Cache-Control", "no-store")
		result, err := next(r)
		var bad badInput
		switch {
		case err == nil:
			reply(w, result)
		case errors.As(err, &bad):
			fail(w, http.StatusBadRequest, "invalid_request_error", bad.Error())
		case errors.Is(err, store.ErrExists):
			fail(w, http.StatusConflict, "invalid_request_error", "a user with this name already exists")
		case errors.Is(err, store.ErrNotFound):
			fail(w, http.StatusNotFound, "invalid_request_error", "it does not exist any more")
		default:
			slog.Error("admin request failed", "path", r.URL.Path, "error", err)
			fail(w, http.StatusServiceUnavailable, "unavailable", "the database is not answering right now")
		}
	}
}

func (g *Gateway) adminOverview(r *http.Request) (any, error) {
	month := budget.Month(time.Now())
	totals, err := g.store.Totals(r.Context(), month)
	if err != nil {
		return nil, err
	}
	type providerState struct {
		Name   string `json:"name"`
		Type   string `json:"type"`
		KeySet bool   `json:"key_set"`
		Used   bool   `json:"used"` // by at least one model
		Paused bool   `json:"paused"`
	}
	providers := []providerState{}
	for name, p := range g.config.Providers {
		used := false
		for _, m := range g.config.Models {
			for _, t := range m.Targets {
				used = used || t.Provider == name
			}
		}
		providers = append(providers, providerState{name, p.Type, p.APIKeyEnv == "" || p.APIKey != "", used, g.breakers[name].open()})
	}
	slices.SortFunc(providers, func(a, b providerState) int { return strings.Compare(a.Name, b.Name) })
	return map[string]any{
		"month": month.Format("2006-01"), "today": time.Now().UTC().Format("2006-01-02"),
		"totals": totals, "providers": providers, "unsent_events": g.usage.Waiting(),
	}, nil
}

func (g *Gateway) adminUsers(r *http.Request) (any, error) {
	users, err := g.store.Users(r.Context(), budget.Month(time.Now()))
	return map[string]any{"users": users}, err
}

func nanos(dollars float64) (int64, error) {
	if !(dollars > 0 && dollars <= 1e6) {
		return 0, badInput("the budget must be above 0 and at most 1,000,000 dollars")
	}
	return int64(math.Round(dollars * 1e9)), nil
}

func (g *Gateway) adminCreateUser(r *http.Request) (any, error) {
	var in struct {
		Name      string
		BudgetUSD float64 `json:"budget_usd"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		return nil, badInput("the request can't be read")
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		return nil, badInput("the name must have 1 to 100 characters")
	}
	amount, err := nanos(in.BudgetUSD)
	if err != nil {
		return nil, err
	}
	key, err := g.store.CreateUser(r.Context(), in.Name, amount)
	return map[string]string{"key": key}, err
}

func userID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, store.ErrNotFound
	}
	return id, nil
}

func (g *Gateway) adminSetBudget(r *http.Request) (any, error) {
	var in struct {
		BudgetUSD float64 `json:"budget_usd"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		return nil, badInput("the request can't be read")
	}
	amount, err := nanos(in.BudgetUSD)
	if err != nil {
		return nil, err
	}
	id, err := userID(r)
	if err != nil {
		return nil, err
	}
	return struct{}{}, g.store.SetBudget(r.Context(), id, amount)
}

func (g *Gateway) adminAddKey(r *http.Request) (any, error) {
	id, err := userID(r)
	if err != nil {
		return nil, err
	}
	key, err := g.store.AddKey(r.Context(), id)
	return map[string]string{"key": key}, err
}

func (g *Gateway) adminRevokeKey(r *http.Request) (any, error) {
	return struct{}{}, g.store.RevokeKey(r.Context(), r.PathValue("prefix"))
}

func (g *Gateway) adminRequests(r *http.Request) (any, error) {
	const page = 50
	q := r.URL.Query()
	list, err := g.store.Requests(r.Context(), q.Get("user"), q.Get("status"), q.Get("before"), page+1)
	if err != nil {
		return nil, err
	}
	more := len(list) > page
	return map[string]any{"requests": list[:min(len(list), page)], "more": more}, nil
}
