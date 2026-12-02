package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/fishpond-studio/Weirgate/internal/cryptox"
)

// devseed is a local-only helper that creates a user, a token, a channel and
// its abilities so the M1 acceptance flow can be exercised by hand.
func main() {
	dsn := os.Getenv("WEIRGATE_DB_DSN")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "WEIRGATE_DB_DSN is required")
		os.Exit(1)
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		panic(err)
	}
	defer db.Close()
	ctx := context.Background()

	var userID int64
	err = db.QueryRowContext(ctx, `
INSERT INTO users (oidc_issuer, oidc_subject, email, name, role)
VALUES ('http://localhost:9090', 'dev-user', 'admin@example.com', 'Dev Admin', 1)
ON CONFLICT (oidc_issuer, oidc_subject) DO UPDATE SET name = users.name
RETURNING id`).Scan(&userID)
	if err != nil {
		panic(err)
	}

	plain, hash, err := cryptox.GenerateToken()
	if err != nil {
		panic(err)
	}
	var tokenID int64
	err = db.QueryRowContext(ctx, `
INSERT INTO tokens (user_id, key_hash, name) VALUES ($1, $2, 'dev')
RETURNING id`, userID, hash).Scan(&tokenID)
	if err != nil {
		panic(err)
	}

	encKey := []byte{0}
	if hexKey := os.Getenv("WEIRGATE_ENCRYPTION_KEY"); hexKey != "" {
		if rawKey, kErr := cryptox.ParseHexKey(hexKey); kErr == nil {
			if c, cErr := cryptox.NewCipher(rawKey); cErr == nil {
				if sealed, sErr := c.Encrypt("sk-dev-placeholder"); sErr == nil {
					encKey = sealed
				}
			}
		}
	}

	var channelID int64
	err = db.QueryRowContext(ctx, `
INSERT INTO channels (owner_id, name, type, base_url, models)
VALUES ($1, 'dev-openai', 'openai', 'https://api.openai.com/v1', ARRAY['gpt-4o','gpt-4o-mini'])
ON CONFLICT (name) DO UPDATE SET updated_at = now()
RETURNING id`, userID).Scan(&channelID)
	if err != nil {
		panic(err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		panic(err)
	}
	defer func() { _ = tx.Rollback() }()

	var lockedChannelID int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM channels WHERE id = $1 FOR UPDATE`, channelID).Scan(&lockedChannelID); err != nil {
		panic(err)
	}
	res, err := tx.ExecContext(ctx, `
UPDATE channel_keys SET key_enc = $3, updated_at = now()
WHERE channel_id = $1 AND position = $2`, channelID, 0, encKey)
	if err != nil {
		panic(err)
	}
	updated, err := res.RowsAffected()
	if err != nil {
		panic(err)
	}
	if updated == 0 {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO channel_keys (channel_id, position, label, key_enc, weight, status)
VALUES ($1, 0, '', $2, 0, 1)`, channelID, encKey); err != nil {
			panic(err)
		}
	}
	if err := tx.Commit(); err != nil {
		panic(err)
	}

	_, err = db.ExecContext(ctx, `
INSERT INTO abilities (model, channel_id, enabled)
SELECT m, $1, true FROM unnest(ARRAY['gpt-4o','gpt-4o-mini']) AS m
ON CONFLICT (model, channel_id) DO UPDATE SET enabled = true`, channelID)
	if err != nil {
		panic(err)
	}

	fmt.Println(plain)
}
