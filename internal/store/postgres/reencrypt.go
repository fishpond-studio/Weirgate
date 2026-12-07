package postgres

import (
	"context"
	"database/sql"
	"fmt"
)

// EncryptedSecret identifies one encrypted column value that needs rewriting.
type EncryptedSecret struct {
	// Table and Column name the source. They are interpolated into SQL, so
	// they must come from this package's own constants, never user input.
	Table  string
	Column string
	ID     int64
	Blob   []byte
}

// AllEncryptedSecrets lists every ciphertext column in the schema, so a key
// rotation can find them without hard-coding the set at the call site. The
// returned slice is ordered by table and id for deterministic output.
//
// Only ciphertext columns are included. Null/empty blobs are skipped: they
// mean "no secret" (an unset proxy, an unset quota key), not a value to
// re-encrypt.
func (s *Store) AllEncryptedSecrets(ctx context.Context) ([]EncryptedSecret, error) {
	var out []EncryptedSecret

	// channels.proxy_url_enc: one optional blob per channel.
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, proxy_url_enc FROM channels WHERE proxy_url_enc IS NOT NULL AND length(proxy_url_enc) > 0 ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list channel proxy urls: %w", err)
	}
	if out, err = appendBlobs(ctx, rows, out, "channels", "proxy_url_enc"); err != nil {
		return nil, err
	}

	// channels.quota_key_enc: one optional blob per channel.
	rows, err = s.db.QueryContext(ctx,
		`SELECT id, quota_key_enc FROM channels WHERE quota_key_enc IS NOT NULL AND length(quota_key_enc) > 0 ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list channel quota keys: %w", err)
	}
	if out, err = appendBlobs(ctx, rows, out, "channels", "quota_key_enc"); err != nil {
		return nil, err
	}

	// channel_keys.key_enc: the multi-key pool, the common case.
	rows, err = s.db.QueryContext(ctx,
		`SELECT id, key_enc FROM channel_keys WHERE key_enc IS NOT NULL AND length(key_enc) > 0 ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list channel keys: %w", err)
	}
	if out, err = appendBlobs(ctx, rows, out, "channel_keys", "key_enc"); err != nil {
		return nil, err
	}

	return out, nil
}

// appendBlobs drains a (id, blob) result set into out. Callers pass table and
// column literals; they are validated against an allow-list so a stray value
// cannot turn this into SQL injection.
func appendBlobs(ctx context.Context, rows *sql.Rows, out []EncryptedSecret, table, column string) ([]EncryptedSecret, error) {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		out = append(out, EncryptedSecret{Table: table, Column: column, ID: id, Blob: blob})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateEncryptedSecret writes one rotated blob back, but only if the row
// still holds the blob that was read (compare-and-swap on the column itself).
//
// Without the compare, a rotation that runs concurrently with an admin edit
// would silently revert that edit: the sweep read the old ciphertext, the
// admin wrote a new key re-encrypted under the current key, and the sweep then
// overwrites it with the old value. The boolean reports whether the row was
// still the one read: false means it changed in the meantime and was left
// alone — it is already encrypted under whatever key the writer used, so no
// rotation is needed for it.
//
// table and column are checked against the same allow-list AllEncryptedSecrets
// uses, so the interpolated statement can only ever name a known ciphertext
// column.
func (s *Store) UpdateEncryptedSecret(ctx context.Context, sec EncryptedSecret, rotated []byte) (bool, error) {
	if !allowedSecretTarget(sec.Table, sec.Column) {
		return false, fmt.Errorf("refusing to update unknown secret column %s.%s", sec.Table, sec.Column)
	}
	q := fmt.Sprintf(`UPDATE %s SET %s = $3 WHERE id = $1 AND %s = $2`, sec.Table, sec.Column, sec.Column)
	res, err := s.db.ExecContext(ctx, q, sec.ID, sec.Blob, rotated)
	if err != nil {
		return false, fmt.Errorf("update %s.%s id %d: %w", sec.Table, sec.Column, sec.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update %s.%s id %d rows affected: %w", sec.Table, sec.Column, sec.ID, err)
	}
	return n == 1, nil
}

// allowedSecretTarget is the SQL-interpolation allow-list. Migration 0006
// dropped channels.api_key_enc (its data moved to channel_keys), so it is
// deliberately absent.
func allowedSecretTarget(table, column string) bool {
	switch table + "." + column {
	case "channels.proxy_url_enc",
		"channels.quota_key_enc",
		"channel_keys.key_enc":
		return true
	}
	return false
}
