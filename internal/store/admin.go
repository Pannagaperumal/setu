package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrExists = errors.New("already exists")

// CreateUser makes a user with a first key. Unlike CreateKey it never changes an existing user.
func (s *Store) CreateUser(ctx context.Context, name string, budgetNanos int64) (key string, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO users (name, monthly_budget_nanos) VALUES ($1, $2) RETURNING id`, name, budgetNanos).Scan(&id)
		if err == nil {
			key, err = addKey(ctx, tx, id)
		}
		return err
	})
	var e *pgconn.PgError
	if errors.As(err, &e) && e.Code == "23505" { // unique violation
		err = ErrExists
	}
	return key, err
}

func (s *Store) AddKey(ctx context.Context, userID int64) (key string, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		key, err = addKey(ctx, tx, userID)
		return err
	})
	var e *pgconn.PgError
	if errors.As(err, &e) && e.Code == "23503" { // no such user
		err = ErrNotFound
	}
	return key, err
}

func (s *Store) SetBudget(ctx context.Context, userID, budgetNanos int64) error {
	tag, err := s.pool.Exec(ctx, `UPDATE users SET monthly_budget_nanos = $2 WHERE id = $1`, userID, budgetNanos)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

type Key struct {
	Prefix    string     `json:"prefix"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at"`
}

type UserSummary struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	BudgetUSD float64 `json:"budget_usd"`
	SpentUSD  float64 `json:"spent_usd"`
	Requests  int64   `json:"requests"`
	Keys      []Key   `json:"keys"`
}

func (s *Store) Users(ctx context.Context, month time.Time) ([]UserSummary, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id, u.name, (u.monthly_budget_nanos / 1e9)::float8,
			(coalesce(s.cost, 0) / 1e9)::float8, coalesce(s.requests, 0),
			(SELECT coalesce(json_agg(json_build_object('prefix', prefix, 'created_at', created_at, 'revoked_at', revoked_at)
				ORDER BY created_at), '[]') FROM api_keys WHERE user_id = u.id)
		FROM users u
		LEFT JOIN (SELECT user_id, sum(cost_nanos) AS cost, count(*) AS requests FROM usage
			WHERE created_at >= $1 AND created_at < $2 GROUP BY user_id) s ON s.user_id = u.id
		ORDER BY u.name`, month, month.AddDate(0, 1, 0))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[UserSummary])
}

type Total struct {
	Day      string  `json:"day"`
	Model    string  `json:"model"`
	Provider string  `json:"provider"`
	Status   string  `json:"status"`
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	CostUSD  float64 `json:"cost_usd"`
}

// Totals sums up a month by day, model, provider and status.
// shortcut: reads every request of the month, keep daily totals in a table when that gets slow.
func (s *Store) Totals(ctx context.Context, month time.Time) ([]Total, error) {
	rows, err := s.pool.Query(ctx, `SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day, model, provider, status,
			count(*), sum(input_tokens + output_tokens)::bigint, (sum(cost_nanos) / 1e9)::float8
		FROM usage WHERE created_at >= $1 AND created_at < $2 GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4`, month, month.AddDate(0, 1, 0))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Total])
}

type Request struct {
	ID            string    `json:"id"`
	CreatedAt     time.Time `json:"created_at"`
	User          string    `json:"user"`
	Model         string    `json:"model"`
	Provider      string    `json:"provider"`
	ProviderModel string    `json:"provider_model"`
	InputTokens   int64     `json:"input_tokens"`
	OutputTokens  int64     `json:"output_tokens"`
	CostUSD       float64   `json:"cost_usd"`
	Status        string    `json:"status"`
	Estimated     bool      `json:"estimated"`
}

// Requests returns the newest requests first. Empty filters match everything. To get the next
// page, before is the last ID of the page before it.
func (s *Store) Requests(ctx context.Context, user, status, before string, limit int) ([]Request, error) {
	rows, err := s.pool.Query(ctx, `SELECT request_id, created_at, u.name, model, provider, provider_model,
			input_tokens, output_tokens, (cost_nanos / 1e9)::float8, status, estimated
		FROM usage JOIN users u ON u.id = user_id
		WHERE ($1 = '' OR u.name = $1) AND ($2 = '' OR status = $2)
			AND ($3 = '' OR (created_at, request_id) < (SELECT created_at, request_id FROM usage WHERE request_id = $3))
		ORDER BY created_at DESC, request_id DESC LIMIT $4`, user, status, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Request])
}
