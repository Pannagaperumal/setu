// Package store keeps users, API keys and the usage ledger in PostgreSQL.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pannagaperumal/setu/internal/usagepb"
)

//go:embed schema.sql
var schema string

var ErrNotFound = errors.New("not found")

type Store struct{ pool *pgxpool.Pool }

func Open(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	// The lock stops two gateways that start together from creating the same table.
	_, err = pool.Exec(ctx, "BEGIN; SELECT pg_advisory_xact_lock(7388); "+schema+" COMMIT;", pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{pool}, nil
}

func (s *Store) Close() { s.pool.Close() }

type User struct {
	ID          int64
	Name        string
	BudgetNanos int64
}

// The keys are long and random, so a fast hash is enough. Passwords would need a slow one.
func hash(key string) []byte { h := sha256.Sum256([]byte(key)); return h[:] }

// CreateKey returns a new key, which can't be shown again. It creates the user or updates the budget.
func (s *Store) CreateKey(ctx context.Context, user string, budgetNanos int64) (key string, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO users (name, monthly_budget_nanos) VALUES ($1, $2)
			ON CONFLICT (name) DO UPDATE SET monthly_budget_nanos = $2 RETURNING id`, user, budgetNanos).Scan(&id)
		if err == nil {
			key, err = addKey(ctx, tx, id)
		}
		return err
	})
	return key, err
}

func addKey(ctx context.Context, tx pgx.Tx, userID int64) (string, error) {
	key := "setu_" + strings.ToLower(rand.Text()+rand.Text())
	_, err := tx.Exec(ctx, `INSERT INTO api_keys (hash, prefix, user_id) VALUES ($1, $2, $3)`, hash(key), key[:13], userID)
	return key, err
}

func (s *Store) RevokeKey(ctx context.Context, prefix string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE api_keys SET revoked_at = now() WHERE prefix = $1 AND revoked_at IS NULL`, prefix)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) UserByKey(ctx context.Context, key string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `SELECT u.id, u.name, u.monthly_budget_nanos FROM api_keys k
		JOIN users u ON u.id = k.user_id WHERE k.hash = $1 AND k.revoked_at IS NULL`, hash(key)).
		Scan(&u.ID, &u.Name, &u.BudgetNanos)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

// Record adds events to the ledger in one transaction. It says for each one whether it was new.
func (s *Store) Record(ctx context.Context, events []*usagepb.UsageEvent) ([]bool, error) {
	added := make([]bool, len(events))
	batch := &pgx.Batch{}
	for i, e := range events {
		status := strings.ToLower(strings.TrimPrefix(e.Status.String(), "STATUS_"))
		batch.Queue(`INSERT INTO usage VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) ON CONFLICT DO NOTHING`,
			e.RequestId, e.UserId, e.Model, e.Provider, e.ProviderModel, e.InputTokens, e.OutputTokens,
			e.CostNanos, status, e.Estimated, e.CreatedAt.AsTime()).
			Exec(func(tag pgconn.CommandTag) error { added[i] = tag.RowsAffected() == 1; return nil })
	}
	return added, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return tx.SendBatch(ctx, batch).Close() })
}

// Spent returns the total cost of a user's requests in the month that starts at month.
func (s *Store) Spent(ctx context.Context, userID int64, month time.Time) (int64, error) {
	var total int64
	err := s.pool.QueryRow(ctx, `SELECT coalesce(sum(cost_nanos), 0)::bigint FROM usage
		WHERE user_id = $1 AND created_at >= $2 AND created_at < $3`, userID, month, month.AddDate(0, 1, 0)).Scan(&total)
	return total, err
}

type ModelUsage struct {
	Model        string  `json:"model"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

func (s *Store) UsageByModel(ctx context.Context, userID int64, month time.Time) ([]ModelUsage, error) {
	rows, err := s.pool.Query(ctx, `SELECT model, count(*), sum(input_tokens)::bigint, sum(output_tokens)::bigint,
		(sum(cost_nanos) / 1e9)::float8 FROM usage
		WHERE user_id = $1 AND created_at >= $2 AND created_at < $3 GROUP BY model ORDER BY model`,
		userID, month, month.AddDate(0, 1, 0))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ModelUsage])
}
