-- name: GetUser :one
SELECT * FROM users WHERE id = ?;

-- name: GetUserForUpdate :one
-- Acquire the transaction's write lock without changing profile fields or
-- timestamps. A plain SELECT cannot lock out a concurrent role change.
UPDATE users SET id = id WHERE id = ? RETURNING *;

-- name: UpsertUser :one
INSERT INTO users (id, login, display_name, email, profile_image_url, role)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET
    login = excluded.login,
    display_name = excluded.display_name,
    email = excluded.email,
    profile_image_url = excluded.profile_image_url,
    updated_at = datetime('now')
RETURNING *;

-- name: ReleaseUserLogin :exec
-- Twitch hands a renamed account's old login to someone else, so another row
-- still holding it is stale. Park it on a placeholder no Twitch login can
-- take; that account's next sign-in restores its current login.
UPDATE users SET login = '~' || id, updated_at = datetime('now') WHERE login = ? AND id <> ?;

-- name: HasUserWithRole :one
SELECT COUNT(*) > 0 FROM (SELECT 1 FROM users WHERE role = ? LIMIT 1);

-- name: ListUsers :many
SELECT * FROM users ORDER BY created_at DESC;

-- name: UpdateUserRole :exec
UPDATE users SET role = ?, updated_at = datetime('now') WHERE id = ?;

-- name: ListUserDisplayNames :many
SELECT id, display_name FROM users WHERE id IN (sqlc.slice('ids'));
