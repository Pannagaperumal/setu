package gateway

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/pannagaperumal/setu/internal/store"
)

const (
	keyFresh = 30 * time.Second // a revoked key or a new budget works this long at most
	keyStale = 10 * time.Minute // known keys keep working this long while PostgreSQL is down
)

type cachedUser struct {
	store.User
	checked time.Time
}

type auth struct {
	store *store.Store
	mu    sync.Mutex
	known map[string]cachedUser // valid keys only, so strangers can't fill it
}

func (a *auth) user(ctx context.Context, key string) (store.User, error) {
	a.mu.Lock()
	cached, ok := a.known[key]
	a.mu.Unlock()
	age := time.Since(cached.checked)
	if ok && age < keyFresh {
		return cached.User, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	user, err := a.store.UserByKey(ctx, key)
	if err != nil && !errors.Is(err, store.ErrNotFound) && ok && age < keyStale {
		slog.Warn("PostgreSQL is not answering, using a known key", "error", err)
		return cached.User, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			delete(a.known, key)
		}
		return user, err
	}
	a.known[key] = cachedUser{user, time.Now()}
	return user, nil
}
