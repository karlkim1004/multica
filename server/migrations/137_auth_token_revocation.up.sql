CREATE TABLE auth_token_revocation (
    token_hash TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_auth_token_revocation_expires_at
    ON auth_token_revocation (expires_at);
