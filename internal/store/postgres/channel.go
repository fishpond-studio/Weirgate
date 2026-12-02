package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// CreateChannel inserts a channel and its abilities in one transaction.
func (s *Store) CreateChannel(ctx context.Context, p channel.CreateParams) (*channel.Record, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create channel: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	mapping, err := marshalMapping(p.ModelMapping)
	if err != nil {
		return nil, err
	}
	quotaConfig, err := json.Marshal(p.QuotaConfig.Normalize())
	if err != nil {
		return nil, fmt.Errorf("encode quota_config: %w", err)
	}

	var rec channel.Record
	var modelsJSON []byte
	var storedMapping []byte
	ad := normalizeAutoDisable(p.AutoDisable)
	kp := p.KeyPolicy.Normalize()
	err = tx.QueryRowContext(ctx, `
INSERT INTO channels (owner_id, name, type, base_url, models, model_mapping, priority, weight, status,
                      auto_disable_enabled, auto_disable_threshold, auto_disable_latency_seconds,
                      auto_disable_status_codes, auto_disable_keywords,
                      key_policy, key_auto_disable_enabled, key_auto_disable_threshold,
                      key_auto_disable_status_codes, key_auto_disable_keywords, key_cooldown_minutes,
                      proxy_url_enc, quota_config, quota_key_enc, disabled_reason)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24)
RETURNING id, owner_id, name, type, base_url, array_to_json(models)::text, model_mapping,
          priority, weight, status, created_at, updated_at, COALESCE(disabled_reason, '')`,
		p.OwnerID, p.Name, p.Type, p.BaseURL, p.Models, mapping, p.Priority, p.Weight, p.Status,
		ad.Enabled, ad.Threshold, ad.LatencySeconds, ad.StatusCodes, ad.Keywords,
		kp.Strategy, kp.AutoDisable.Enabled, kp.AutoDisable.Threshold,
		kp.AutoDisable.StatusCodes, kp.AutoDisable.Keywords, kp.CooldownMinutes,
		p.ProxyURLEnc, quotaConfig, p.QuotaKeyEnc, nullText(initialDisabledReason(p.Status)),
	).Scan(&rec.ID, &rec.OwnerID, &rec.Name, &rec.Type, &rec.BaseURL, &modelsJSON,
		&storedMapping, &rec.Priority, &rec.Weight, &rec.Status, &rec.CreatedAt, &rec.UpdatedAt, &rec.DisabledReason)
	if err != nil {
		return nil, translateChannelErr(err)
	}
	if err := json.Unmarshal(modelsJSON, &rec.Models); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}
	rec.ModelMapping = p.ModelMapping
	rec.AutoDisable = ad
	rec.KeyPolicy = kp
	rec.ProxyURLEnc = p.ProxyURLEnc
	rec.QuotaConfig = p.QuotaConfig.Normalize()
	rec.QuotaKeyEnc = p.QuotaKeyEnc

	if err := syncChannelKeys(ctx, tx, rec.ID, nil, p.Keys); err != nil {
		return nil, err
	}
	rec.Keys, err = loadChannelKeys(ctx, tx, rec.ID)
	if err != nil {
		return nil, err
	}

	if err := insertAbilities(ctx, tx, rec.ID, routedModels(p.Models, p.ModelMapping), p.Priority, p.Weight, p.Status); err != nil {
		return nil, err
	}

	p.Audit.ObjectType = "channel"
	p.Audit.ObjectID = fmt.Sprint(rec.ID)
	p.Audit.After = auditChannelView(rec)
	if err := insertAudit(ctx, tx, p.Audit); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create channel: %w", err)
	}
	return &rec, nil
}

// UpdateChannel applies a partial update and rebuilds abilities atomically.
func (s *Store) UpdateChannel(ctx context.Context, id int64, p channel.UpdateParams) (*channel.Record, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update channel: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := loadChannelForUpdate(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	before := auditChannelView(*current)

	if p.Name != nil {
		current.Name = *p.Name
	}
	if p.BaseURL != nil {
		current.BaseURL = *p.BaseURL
	}
	if p.Models != nil {
		current.Models = p.Models
	}
	if p.ModelMapping != nil {
		current.ModelMapping = p.ModelMapping
	}
	if p.Priority != nil {
		current.Priority = *p.Priority
	}
	if p.Weight != nil {
		current.Weight = *p.Weight
	}
	if p.Status != nil {
		// Only an actual transition re-states the reason. The panel form submits
		// status on every save, so treating an unchanged value as a fresh
		// decision would turn a keys_exhausted disable into a manual one and
		// silently cancel its cooldown recovery.
		switch {
		case *p.Status == channel.StatusEnabled:
			current.Status = channel.StatusEnabled
			current.DisabledReason = ""
		case current.Status != channel.StatusDisabled:
			current.Status = channel.StatusDisabled
			current.DisabledReason = channel.DisableReasonManual
		}
	}
	if p.AutoDisable != nil {
		current.AutoDisable = normalizeAutoDisable(*p.AutoDisable)
	}
	if p.KeyPolicy != nil {
		current.KeyPolicy = p.KeyPolicy.Normalize()
	}
	if p.ProxyURLEnc != nil {
		current.ProxyURLEnc = p.ProxyURLEnc
	}
	if p.QuotaConfig != nil {
		current.QuotaConfig = p.QuotaConfig.Normalize()
	}
	if p.QuotaKeyEnc != nil {
		if len(p.QuotaKeyEnc) == 0 {
			current.QuotaKeyEnc = nil
		} else {
			current.QuotaKeyEnc = p.QuotaKeyEnc
		}
	}

	mapping, err := marshalMapping(current.ModelMapping)
	if err != nil {
		return nil, err
	}
	quotaConfig, err := json.Marshal(current.QuotaConfig)
	if err != nil {
		return nil, fmt.Errorf("encode quota_config: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
UPDATE channels SET
  name = $2, base_url = $3, models = $4, model_mapping = $5,
  priority = $6, weight = $7, status = $8,
  auto_disable_enabled = $9, auto_disable_threshold = $10, auto_disable_latency_seconds = $11,
  auto_disable_status_codes = $12, auto_disable_keywords = $13,
  key_policy = $14, key_auto_disable_enabled = $15, key_auto_disable_threshold = $16,
  key_auto_disable_status_codes = $17, key_auto_disable_keywords = $18, key_cooldown_minutes = $19,
  proxy_url_enc = $20, quota_config = $21, quota_key_enc = $22,
  disabled_reason = $23, updated_at = now()
WHERE id = $1`,
		id, current.Name, current.BaseURL, current.Models, mapping,
		current.Priority, current.Weight, current.Status,
		current.AutoDisable.Enabled, current.AutoDisable.Threshold, current.AutoDisable.LatencySeconds,
		current.AutoDisable.StatusCodes, current.AutoDisable.Keywords,
		current.KeyPolicy.Strategy, current.KeyPolicy.AutoDisable.Enabled, current.KeyPolicy.AutoDisable.Threshold,
		current.KeyPolicy.AutoDisable.StatusCodes, current.KeyPolicy.AutoDisable.Keywords, current.KeyPolicy.CooldownMinutes,
		current.ProxyURLEnc, quotaConfig, current.QuotaKeyEnc, nullText(current.DisabledReason))
	if err != nil {
		return nil, translateChannelErr(err)
	}

	if p.Keys != nil {
		if err := syncChannelKeys(ctx, tx, id, current.Keys, p.Keys); err != nil {
			return nil, err
		}
		// A full sync is the third way the last usable key can disappear, so it
		// needs the same closing check as the two disable paths. Without it an
		// admin who deletes the enabled rows and keeps a disabled one leaves a
		// channel that reports itself up while every request to it fails.
		var usable int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM channel_keys WHERE channel_id = $1 AND status = $2`,
			id, channel.StatusEnabled).Scan(&usable); err != nil {
			return nil, fmt.Errorf("count usable channel keys: %w", err)
		}
		if usable == 0 && current.Status == channel.StatusEnabled {
			if _, err := tx.ExecContext(ctx,
				`UPDATE channels SET status = $2, disabled_reason = $3, updated_at = now() WHERE id = $1`,
				id, channel.StatusDisabled, channel.DisableReasonKeysExhausted); err != nil {
				return nil, fmt.Errorf("disable exhausted channel: %w", err)
			}
			current.Status = channel.StatusDisabled
			current.DisabledReason = channel.DisableReasonKeysExhausted
		}
	}

	// Abilities mirror the channel's routable names: its model list plus any
	// public alias introduced by the mapping, with priority, weight and status.
	if err := replaceAbilities(ctx, tx, id, routedModels(current.Models, current.ModelMapping), current.Priority, current.Weight, current.Status); err != nil {
		return nil, err
	}

	updated, err := loadChannelForUpdate(ctx, tx, id)
	if err != nil {
		return nil, err
	}

	p.Audit.ObjectType = "channel"
	p.Audit.ObjectID = fmt.Sprint(id)
	p.Audit.Before = before
	p.Audit.After = auditChannelView(*updated)
	if err := insertAudit(ctx, tx, p.Audit); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update channel: %w", err)
	}
	return updated, nil
}

// DisableChannel soft-deletes a channel and disables its abilities.
//
// reason records why it went down (see channel.DisableReason*); only
// keys_exhausted lets a later cooldown bring the channel back.
func (s *Store) DisableChannel(ctx context.Context, id int64, reason string, audit channel.AuditEntry) (*channel.Record, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin disable channel: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := loadChannelForUpdate(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	before := auditChannelView(*current)

	_, err = tx.ExecContext(ctx, `
UPDATE channels SET status = $2, disabled_reason = $3, updated_at = now() WHERE id = $1`,
		id, channel.StatusDisabled, reason)
	if err != nil {
		return nil, fmt.Errorf("disable channel: %w", err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE abilities SET enabled = false WHERE channel_id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("disable abilities: %w", err)
	}

	current.Status = channel.StatusDisabled
	current.DisabledReason = reason

	audit.ObjectType = "channel"
	audit.ObjectID = fmt.Sprint(id)
	audit.Before = before
	audit.After = auditChannelView(*current)
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit disable channel: %w", err)
	}
	return current, nil
}

// initialDisabledReason marks a channel created in the disabled state as a
// manual disable: it was an explicit choice, so no cooldown may undo it.
func initialDisabledReason(status int) string {
	if status == channel.StatusDisabled {
		return channel.DisableReasonManual
	}
	return ""
}

// GetChannel loads one channel with its owner name and key pool.
func (s *Store) GetChannel(ctx context.Context, id int64) (*channel.Record, error) {
	rec, err := s.scanChannel(s.db.QueryRowContext(ctx, channelSelect+` WHERE c.id = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := attachKeys(ctx, s.db, []*channel.Record{rec}); err != nil {
		return nil, err
	}
	return rec, nil
}

// ListRecords returns channels matching the filter.
func (s *Store) ListRecords(ctx context.Context, f channel.Filter) ([]*channel.Record, int64, error) {
	where, args := buildChannelWhere(f)

	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM channels c`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count channels: %w", err)
	}

	args = append(args, f.Limit(), f.Offset())
	rows, err := s.db.QueryContext(ctx,
		channelSelect+where+` ORDER BY c.id LIMIT $`+fmt.Sprint(len(args)-1)+` OFFSET $`+fmt.Sprint(len(args)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list channels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*channel.Record
	for rows.Next() {
		rec, err := s.scanChannel(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("list channels: %w", err)
	}
	if err := attachKeys(ctx, s.db, out); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// buildChannelWhere turns a filter into a WHERE clause with numbered placeholders.
func buildChannelWhere(f channel.Filter) (string, []any) {
	var conds []string
	var args []any

	add := func(cond string, value any) {
		args = append(args, value)
		conds = append(conds, fmt.Sprintf(cond, len(args)))
	}

	if f.Type != "" {
		add("c.type = $%d", f.Type)
	}
	if f.Model != "" {
		add("c.models @> ARRAY[$%d]::text[]", f.Model)
	}
	if f.Status != nil {
		add("c.status = $%d", *f.Status)
	}
	if f.Owner != nil {
		add("c.owner_id = $%d", *f.Owner)
	}

	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

const channelSelect = `
SELECT c.id, c.owner_id, COALESCE(u.name, ''), c.name, c.type, c.base_url,
       array_to_json(c.models)::text, c.model_mapping, c.priority, c.weight, c.status, c.created_at, c.updated_at,
       c.auto_disable_enabled, c.auto_disable_threshold, c.auto_disable_latency_seconds,
       array_to_json(c.auto_disable_status_codes)::text, array_to_json(c.auto_disable_keywords)::text,
       c.key_policy, c.key_auto_disable_enabled, c.key_auto_disable_threshold,
       array_to_json(c.key_auto_disable_status_codes)::text, array_to_json(c.key_auto_disable_keywords)::text,
       c.key_cooldown_minutes,
       c.disabled_reason,
       c.proxy_url_enc, c.quota_config, c.quota_key_enc
FROM channels c
LEFT JOIN users u ON u.id = c.owner_id`

type scanner interface {
	Scan(dest ...any) error
}

func (s *Store) scanChannel(row scanner) (*channel.Record, error) {
	rec, err := scanChannelRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, channel.ErrNotFound
	}
	return rec, err
}

// loadChannelForUpdate locks the channel row for the duration of the transaction.
//
// FOR UPDATE cannot be used with the owner join (PostgreSQL rejects it on the
// nullable side), so the row is locked first and then read through the join.
func loadChannelForUpdate(ctx context.Context, tx *sql.Tx, id int64) (*channel.Record, error) {
	if _, err := tx.ExecContext(ctx, `SELECT id FROM channels WHERE id = $1 FOR UPDATE`, id); err != nil {
		if isNoRows(err) {
			return nil, channel.ErrNotFound
		}
		return nil, fmt.Errorf("lock channel: %w", err)
	}

	row := tx.QueryRowContext(ctx, channelSelect+` WHERE c.id = $1`, id)
	rec, err := scanChannelRow(row)
	if isNoRows(err) {
		return nil, channel.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := attachKeys(ctx, tx, []*channel.Record{rec}); err != nil {
		return nil, err
	}
	return rec, nil
}

// isNoRows reports whether err wraps sql.ErrNoRows.
func isNoRows(err error) bool {
	return err != nil && errors.Is(err, sql.ErrNoRows)
}

// scanChannelRow decodes one channel row.
//
// TEXT[] columns cannot be scanned straight into []string through
// database/sql, so they go through array_to_json. Keys are loaded separately
// by attachKeys.
func scanChannelRow(row scanner) (*channel.Record, error) {
	var rec channel.Record
	var modelsJSON []byte
	var mapping []byte
	var codesJSON, keywordsJSON, quotaConfig []byte
	var keyCodesJSON, keyKeywordsJSON []byte
	var disabledReason sql.NullString

	err := row.Scan(&rec.ID, &rec.OwnerID, &rec.OwnerName, &rec.Name, &rec.Type, &rec.BaseURL,
		&modelsJSON, &mapping, &rec.Priority, &rec.Weight, &rec.Status,
		&rec.CreatedAt, &rec.UpdatedAt,
		&rec.AutoDisable.Enabled, &rec.AutoDisable.Threshold, &rec.AutoDisable.LatencySeconds,
		&codesJSON, &keywordsJSON,
		&rec.KeyPolicy.Strategy, &rec.KeyPolicy.AutoDisable.Enabled, &rec.KeyPolicy.AutoDisable.Threshold,
		&keyCodesJSON, &keyKeywordsJSON, &rec.KeyPolicy.CooldownMinutes,
		&disabledReason, &rec.ProxyURLEnc, &quotaConfig, &rec.QuotaKeyEnc)
	if err != nil {
		return nil, fmt.Errorf("scan channel: %w", err)
	}
	rec.DisabledReason = disabledReason.String
	if err := json.Unmarshal(modelsJSON, &rec.Models); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}

	if err := json.Unmarshal(mapping, &rec.ModelMapping); err != nil {
		return nil, fmt.Errorf("decode model_mapping: %w", err)
	}
	if rec.ModelMapping == nil {
		rec.ModelMapping = map[string]string{}
	}
	if err := json.Unmarshal(codesJSON, &rec.AutoDisable.StatusCodes); err != nil {
		return nil, fmt.Errorf("decode auto_disable_status_codes: %w", err)
	}
	if err := json.Unmarshal(keywordsJSON, &rec.AutoDisable.Keywords); err != nil {
		return nil, fmt.Errorf("decode auto_disable_keywords: %w", err)
	}
	rec.AutoDisable = normalizeAutoDisable(rec.AutoDisable)
	if err := json.Unmarshal(keyCodesJSON, &rec.KeyPolicy.AutoDisable.StatusCodes); err != nil {
		return nil, fmt.Errorf("decode key_auto_disable_status_codes: %w", err)
	}
	if err := json.Unmarshal(keyKeywordsJSON, &rec.KeyPolicy.AutoDisable.Keywords); err != nil {
		return nil, fmt.Errorf("decode key_auto_disable_keywords: %w", err)
	}
	rec.KeyPolicy = rec.KeyPolicy.Normalize()
	if err := json.Unmarshal(quotaConfig, &rec.QuotaConfig); err != nil {
		return nil, fmt.Errorf("decode quota_config: %w", err)
	}
	rec.QuotaConfig = rec.QuotaConfig.Normalize()
	return &rec, nil
}

// normalizeAutoDisable fills defaults so stored and in-memory forms agree.
func normalizeAutoDisable(ad channel.AutoDisable) channel.AutoDisable {
	if ad.Threshold < 1 {
		ad.Threshold = 5
	}
	if ad.StatusCodes == nil {
		ad.StatusCodes = []int{}
	}
	if ad.Keywords == nil {
		ad.Keywords = []string{}
	}
	return ad
}

// routedModels is the channel's model list plus every public alias the
// mapping introduces, so a mapped alias is routable like a listed model.
func routedModels(models []string, mapping map[string]string) []string {
	out := append([]string(nil), models...)
	seen := make(map[string]bool, len(models))
	for _, m := range models {
		seen[m] = true
	}
	for public := range mapping {
		if !seen[public] {
			seen[public] = true
			out = append(out, public)
		}
	}
	return out
}

func insertAbilities(ctx context.Context, tx *sql.Tx, channelID int64, models []string, priority int64, weight, status int) error {
	enabled := status == channel.StatusEnabled
	for _, m := range models {
		_, err := tx.ExecContext(ctx, `
INSERT INTO abilities (model, channel_id, enabled, priority, weight) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (model, channel_id) DO UPDATE SET
  enabled = EXCLUDED.enabled, priority = EXCLUDED.priority, weight = EXCLUDED.weight`,
			m, channelID, enabled, priority, weight)
		if err != nil {
			return fmt.Errorf("insert ability %s: %w", m, err)
		}
	}
	return nil
}

// replaceAbilities makes the abilities table match the channel exactly:
// models removed from the channel are deleted, the rest are upserted with the
// channel's current priority, weight and status.
func replaceAbilities(ctx context.Context, tx *sql.Tx, channelID int64, models []string, priority int64, weight, status int) error {
	_, err := tx.ExecContext(ctx, `
DELETE FROM abilities WHERE channel_id = $1 AND NOT (model = ANY($2))`, channelID, models)
	if err != nil {
		return fmt.Errorf("prune abilities: %w", err)
	}

	enabled := status == channel.StatusEnabled
	for _, m := range models {
		_, err := tx.ExecContext(ctx, `
INSERT INTO abilities (model, channel_id, enabled, priority, weight) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (model, channel_id) DO UPDATE SET
  enabled = EXCLUDED.enabled, priority = EXCLUDED.priority, weight = EXCLUDED.weight`,
			m, channelID, enabled, priority, weight)
		if err != nil {
			return fmt.Errorf("upsert ability %s: %w", m, err)
		}
	}
	return nil
}

func insertAudit(ctx context.Context, tx *sql.Tx, e channel.AuditEntry) error {
	before, err := json.Marshal(e.Before)
	if err != nil {
		return fmt.Errorf("encode audit before: %w", err)
	}
	after, err := json.Marshal(e.After)
	if err != nil {
		return fmt.Errorf("encode audit after: %w", err)
	}

	// Actor 0 means "system" (e.g. auto-disable); the FK requires NULL.
	_, err = tx.ExecContext(ctx, `
INSERT INTO audit_logs (actor_user_id, action, object_type, object_id, before, after, ip)
VALUES (NULLIF($1, 0), $2, $3, $4, $5, $6, NULLIF($7, '')::inet)`,
		e.ActorUserID, e.Action, e.ObjectType, e.ObjectID, nullJSON(e.Before, before), nullJSON(e.After, after), e.IP)
	if err != nil {
		return fmt.Errorf("insert audit: %w", err)
	}
	return nil
}

func nullJSON(v any, encoded []byte) any {
	if v == nil {
		return nil
	}
	return encoded
}

// nullText maps the empty string to SQL NULL, which the disabled_reason CHECK
// requires for "no reason" (an empty string is not one of the allowed values).
func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func marshalMapping(m map[string]string) ([]byte, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode model_mapping: %w", err)
	}
	return b, nil
}

// auditChannelView is the redacted shape stored in audit_logs: never a key.
func auditChannelView(rec channel.Record) map[string]any {
	enabledKeys := 0
	for _, k := range rec.Keys {
		if k.Status == channel.StatusEnabled {
			enabledKeys++
		}
	}
	return map[string]any{
		"name":             rec.Name,
		"type":             rec.Type,
		"base_url":         rec.BaseURL,
		"models":           rec.Models,
		"model_mapping":    rec.ModelMapping,
		"priority":         rec.Priority,
		"weight":           rec.Weight,
		"status":           rec.Status,
		"disabled_reason":  rec.DisabledReason,
		"auto_disable":     rec.AutoDisable,
		"key_policy":       rec.KeyPolicy.Strategy,
		"key_auto_disable": rec.KeyPolicy.AutoDisable.Enabled,
		"keys_total":       len(rec.Keys),
		"keys_enabled":     enabledKeys,
		"quota_query":      rec.QuotaConfig.Enabled,
	}
}

func translateChannelErr(err error) error {
	msg := err.Error()
	if strings.Contains(msg, "channels_name_unique") {
		return channel.ErrNameTaken
	}
	return fmt.Errorf("channel write: %w", err)
}
