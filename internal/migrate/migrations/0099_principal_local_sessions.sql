-- cambrian:not-destructive: creates one new table; no existing row is touched
-- Local-account sessions that survive a kernel restart (ENGINE-REQ-39, CAMBR-DF198).
--
-- One row per signed-in local-account token. token_hash is the hex SHA-256 of
-- the opaque token; the token itself is never stored. A row is deleted on
-- revoke, when an expired token is presented, and by the prune each new
-- sign-in runs (expires_at <= now). Deleting the person deletes the sessions.
--
-- Rollback: DROP TABLE principal_local_sessions;

CREATE TABLE IF NOT EXISTS principal_local_sessions (
    token_hash   TEXT PRIMARY KEY CHECK (token_hash <> ''),
    principal_id TEXT NOT NULL REFERENCES principals (id) ON DELETE CASCADE,
    expires_at   TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS principal_local_sessions_expires_idx ON principal_local_sessions (expires_at);
