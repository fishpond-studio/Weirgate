package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/fishpond-studio/Weirgate/internal/store/postgres"
)

// maxSecretCASAttempts bounds how often one row is retried when concurrent
// writers keep replacing its ciphertext. Exhausting it is treated as a failure
// (non-zero exit) rather than guessing that the last writer used the new key.
const maxSecretCASAttempts = 4

type secretReencryptStore interface {
	AllEncryptedSecrets(ctx context.Context) ([]postgres.EncryptedSecret, error)
	FindEncryptedSecret(ctx context.Context, sec postgres.EncryptedSecret) ([]byte, bool, error)
	UpdateEncryptedSecret(ctx context.Context, sec postgres.EncryptedSecret, rotated []byte) (bool, error)
}

// runReencrypt rewrites every encrypted secret under the current
// WEIRGATE_ENCRYPTION_KEY, using WEIRGATE_ENCRYPTION_KEY_PREVIOUS to open
// blobs written before a rotation.
//
// Intended sequence for rotating the encryption key:
//
//  1. Set WEIRGATE_ENCRYPTION_KEY to the new key and
//     WEIRGATE_ENCRYPTION_KEY_PREVIOUS to the old one. Restart the gateway;
//     decryption of old rows now uses the retired-key fallback.
//  2. Run `weirgate -reencrypt-secrets` (same env). Every blob is rewritten
//     under the new key.
//  3. Remove WEIRGATE_ENCRYPTION_KEY_PREVIOUS and restart.
//
// Step 2 is idempotent: running it twice re-encrypts only what still needs it.
func runReencrypt() error {
	env, err := config.LoadEnv()
	if err != nil {
		return err
	}
	if len(env.EncryptionKeyPrevious) == 0 {
		return fmt.Errorf("WEIRGATE_ENCRYPTION_KEY_PREVIOUS is empty: nothing to rotate from, " +
			"or the previous key was already removed")
	}

	logger := newLogger(env)
	keyring, err := cryptox.NewKeyring(env.EncryptionKey, env.EncryptionKeyPrevious...)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	db, err := postgres.Open(ctx, env.DBDSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	return reencryptSecrets(ctx, postgres.NewStore(db), keyring, logger)
}

func reencryptSecrets(
	ctx context.Context,
	store secretReencryptStore,
	keyring *cryptox.Keyring,
	logger *slog.Logger,
) error {
	secrets, err := store.AllEncryptedSecrets(ctx)
	if err != nil {
		return err
	}

	var rotated, alreadyCurrent, changedDuring, failed int
	recordFailure := func(msg string, sec postgres.EncryptedSecret, err error) {
		logger.Error(msg, "table", sec.Table, "column", sec.Column, "id", sec.ID, "err", err)
		failed++
	}

	for _, sec := range secrets {
		contended := false
		for attempt := 1; ; attempt++ {
			next, needsRewrite, err := keyring.Reencrypt(sec.Blob)
			if err != nil {
				recordFailure("cannot re-encrypt secret", sec, err)
				break
			}
			if !needsRewrite {
				if contended {
					changedDuring++
				} else {
					alreadyCurrent++
				}
				break
			}

			updated, err := store.UpdateEncryptedSecret(ctx, sec, next)
			if err != nil {
				recordFailure("cannot write re-encrypted secret", sec, err)
				break
			}
			if updated {
				rotated++
				break
			}

			// CAS miss: someone changed or deleted the row. Do NOT assume the
			// writer used the current key — during a rolling restart an old
			// replica may still seal new values under a retired key. Re-read
			// and re-encrypt whatever is actually stored now.
			contended = true
			if attempt >= maxSecretCASAttempts {
				recordFailure("secret kept changing during rotation", sec,
					fmt.Errorf("kept changing across %d attempts", maxSecretCASAttempts))
				break
			}
			blob, found, err := store.FindEncryptedSecret(ctx, sec)
			if err != nil {
				recordFailure("cannot re-read secret after concurrent update", sec, err)
				break
			}
			if !found {
				// Row deleted or secret cleared: no ciphertext remains that
				// could be stranded by removing the previous key. Counted as
				// changed_during because the row mutated after the snapshot.
				logger.Info("secret removed or cleared during rotation",
					"table", sec.Table, "column", sec.Column, "id", sec.ID)
				changedDuring++
				break
			}
			sec.Blob = blob
		}
	}

	// Verification sweep catches rows inserted after the initial snapshot
	// (e.g. an old-key replica still serving writes) and confirms nothing is
	// left sealed under a retired key before reporting success.
	leftover, err := countUnrotatedSecrets(ctx, store, keyring, logger)
	if err != nil {
		return fmt.Errorf("post-rotation verification scan failed: %w", err)
	}

	logger.Info("re-encryption summary",
		"rotated", rotated,
		"already_current", alreadyCurrent,
		"changed_during", changedDuring,
		"failed", failed,
		"unrotated_after_scan", leftover,
		"total", len(secrets))

	if failed > 0 || leftover > 0 {
		return fmt.Errorf("%d secret(s) could not be re-encrypted and %d secret(s) still use a previous key; "+
			"keep WEIRGATE_ENCRYPTION_KEY_PREVIOUS and re-run -reencrypt-secrets after all replicas use the current key "+
			"(%d rotated, %d already current, %d changed during)",
			failed, leftover, rotated, alreadyCurrent, changedDuring)
	}
	return nil
}

func countUnrotatedSecrets(
	ctx context.Context,
	store secretReencryptStore,
	keyring *cryptox.Keyring,
	logger *slog.Logger,
) (int, error) {
	if logger == nil {
		logger = slog.Default()
	}
	remaining, err := store.AllEncryptedSecrets(ctx)
	if err != nil {
		return 0, err
	}
	leftover := 0
	for _, sec := range remaining {
		_, needsRewrite, err := keyring.Reencrypt(sec.Blob)
		if err != nil {
			logger.Warn("unreadable secret remains after rotation sweep",
				"table", sec.Table, "column", sec.Column, "id", sec.ID, "err", err)
			leftover++
			continue
		}
		if needsRewrite {
			logger.Warn("unrotated secret remains after rotation sweep",
				"table", sec.Table, "column", sec.Column, "id", sec.ID)
			leftover++
		}
	}
	return leftover, nil
}
