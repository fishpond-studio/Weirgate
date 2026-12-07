package main

import (
	"context"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/fishpond-studio/Weirgate/internal/store/postgres"
)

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
	store := postgres.NewStore(db)

	secrets, err := store.AllEncryptedSecrets(ctx)
	if err != nil {
		return err
	}

	var rotated, alreadyCurrent, changedDuring, failed int
	var firstErr error
	for _, sec := range secrets {
		next, changed, err := keyring.Reencrypt(sec.Blob)
		if err != nil {
			// One unreadable blob must not abort the whole rotation: report it
			// and keep going. The command exits non-zero at the end so the
			// operator never removes the previous key on a partial rotation —
			// any un-rewritten row would become permanently unreadable.
			logger.Error("cannot re-encrypt secret",
				"table", sec.Table, "column", sec.Column, "id", sec.ID, "err", err)
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("%s.%s id %d: %w", sec.Table, sec.Column, sec.ID, err)
			}
			continue
		}
		if !changed {
			alreadyCurrent++
			continue
		}
		updated, err := store.UpdateEncryptedSecret(ctx, sec, next)
		if err != nil {
			logger.Error("cannot write re-encrypted secret",
				"table", sec.Table, "column", sec.Column, "id", sec.ID, "err", err)
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !updated {
			// The row changed between the read and the write — typically an
			// admin saved a new secret during the sweep. The writer already
			// encrypted it under the current key, so there is nothing to do.
			// Counted separately so a re-run can confirm a clean sweep.
			logger.Info("secret changed during rotation, left as written",
				"table", sec.Table, "column", sec.Column, "id", sec.ID)
			changedDuring++
			continue
		}
		rotated++
	}

	logger.Info("re-encryption summary",
		"rotated", rotated,
		"already_current", alreadyCurrent,
		"changed_during", changedDuring,
		"failed", failed,
		"total", len(secrets))

	if failed > 0 {
		return fmt.Errorf("%d secret(s) could not be re-encrypted; keep "+
			"WEIRGATE_ENCRYPTION_KEY_PREVIOUS and re-run after repairing them (%d rotated, %d already current, %d changed during): %w",
			failed, rotated, alreadyCurrent, changedDuring, firstErr)
	}
	return nil
}
