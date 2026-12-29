-- name: RevokeAuthToken :exec
INSERT INTO auth_token_revocation (token_hash, expires_at)
VALUES ($1, $2)
ON CONFLICT (token_hash) DO NOTHING;

-- name: IsAuthTokenRevoked :one
SELECT EXISTS (
    SELECT 1 FROM auth_token_revocation
    WHERE token_hash = $1 AND expires_at > now()
);

-- name: DeleteExpiredAuthTokenRevocations :execrows
DELETE FROM auth_token_revocation WHERE expires_at <= now();
