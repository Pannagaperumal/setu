CREATE TABLE IF NOT EXISTS users (
    id                   BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name                 TEXT NOT NULL UNIQUE,
    monthly_budget_nanos BIGINT NOT NULL CHECK (monthly_budget_nanos >= 0)
);

-- Only the hash is stored. The prefix is there so that people can tell keys apart.
CREATE TABLE IF NOT EXISTS api_keys (
    hash       BYTEA PRIMARY KEY,
    prefix     TEXT NOT NULL UNIQUE,
    user_id    BIGINT NOT NULL REFERENCES users (id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at TIMESTAMPTZ
);

-- The ledger: one row per request. The primary key makes a repeated event harmless.
CREATE TABLE IF NOT EXISTS usage (
    request_id     TEXT PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users (id),
    model          TEXT NOT NULL,
    provider       TEXT NOT NULL,
    provider_model TEXT NOT NULL,
    input_tokens   BIGINT NOT NULL,
    output_tokens  BIGINT NOT NULL,
    cost_nanos     BIGINT NOT NULL,
    status         TEXT NOT NULL,
    estimated      BOOLEAN NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS usage_user_time ON usage (user_id, created_at);
CREATE INDEX IF NOT EXISTS usage_time ON usage (created_at, request_id);
