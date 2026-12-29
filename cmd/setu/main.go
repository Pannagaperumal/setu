// Setu is a gateway between applications and LLM providers.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/pannagaperumal/setu/internal/budget"
	"github.com/pannagaperumal/setu/internal/config"
	"github.com/pannagaperumal/setu/internal/gateway"
	"github.com/pannagaperumal/setu/internal/store"
	"github.com/pannagaperumal/setu/internal/usage"
)

const help = `Usage:
  setu serve                             start the gateway
  setu keys create -user NAME -budget 5  create a key with a monthly budget in US dollars
  setu keys revoke -prefix setu_abc      stop a key from working

Environment: DATABASE_URL, REDIS_URL, NATS_URL, SETU_CONFIG (config.json), SETU_ADDR (:8080),
SETU_ADMIN_KEY (turns on the admin panel at /admin/, at least 24 characters),
SURAKSHA_URL and SURAKSHA_API_KEY (optional: ask Suraksha before each request)
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	var err error
	switch {
	case len(args) == 1 && args[0] == "serve":
		err = serve(ctx)
	case len(args) >= 2 && args[0] == "keys":
		err = keys(ctx, args[1], args[2:])
	default:
		fmt.Fprint(os.Stderr, help)
		os.Exit(2)
	}
	if err != nil {
		slog.Error("setu stopped", "error", err)
		os.Exit(1)
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func openStore(ctx context.Context) (*store.Store, error) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return nil, errors.New("DATABASE_URL is not set")
	}
	return store.Open(ctx, url)
}

func keys(ctx context.Context, action string, args []string) error {
	flags := flag.NewFlagSet("keys", flag.ExitOnError)
	user := flags.String("user", "", "name of the user")
	dollars := flags.Float64("budget", 0, "monthly budget in US dollars")
	prefix := flags.String("prefix", "", "first 13 characters of the key")
	flags.Parse(args)
	s, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	switch {
	case action == "create" && *user != "" && *dollars > 0 && *dollars <= 1e6:
		key, err := s.CreateKey(ctx, *user, int64(math.Round(*dollars*1e9)))
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Save this key now, it can't be shown again:")
		fmt.Println(key)
		return nil
	case action == "revoke" && *prefix != "":
		return s.RevokeKey(ctx, *prefix)
	}
	return errors.New("run setu without arguments for help. A budget must be above 0 and at most 1000000")
}

func serve(ctx context.Context) error {
	c, err := config.Load(env("SETU_CONFIG", "config.json"))
	if err != nil {
		return err
	}
	s, err := openStore(ctx)
	if err != nil {
		return fmt.Errorf("PostgreSQL: %w", err)
	}
	defer s.Close()
	options, err := redis.ParseURL(env("REDIS_URL", "redis://localhost:6379/0"))
	if err != nil {
		return err
	}
	b := &budget.Budget{Redis: redis.NewClient(options), Spent: s.Spent}
	defer b.Redis.Close()
	if err := b.Redis.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	u, err := usage.Open(ctx, env("NATS_URL", "nats://localhost:4222"), s, b)
	if err != nil {
		return fmt.Errorf("NATS: %w", err)
	}

	adminKey := os.Getenv("SETU_ADMIN_KEY")
	if adminKey != "" && len(adminKey) < 24 {
		return errors.New("SETU_ADMIN_KEY is too short, use at least 24 characters")
	}
	suraksha, err := gateway.NewSuraksha(os.Getenv("SURAKSHA_URL"), os.Getenv("SURAKSHA_API_KEY"))
	if err != nil {
		return err
	}
	limit := time.Duration(c.MaxRequestSeconds) * time.Second
	server := &http.Server{
		Addr: env("SETU_ADDR", ":8080"), Handler: gateway.New(c, s, b, u, adminKey, suraksha).Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	background, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	go u.Run(background)
	go u.Reap(background, min(limit/4, 30*time.Second))

	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	slog.Info("setu is listening", "address", server.Addr, "models", len(c.Models), "suraksha", suraksha != nil)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	slog.Info("stopping, waiting for open requests")
	finish, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	err = server.Shutdown(finish)
	send, cancelSend := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelSend()
	u.Close(send)
	return err
}
