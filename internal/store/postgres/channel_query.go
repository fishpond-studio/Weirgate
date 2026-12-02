package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// ListChannels implements channel.Store: every channel, enabled or not.
//
// This is the routing cache's full-load path, deliberately separate from
// ListRecords: the admin pagination query clamps page size (Filter.Limit
// caps at 50), and reusing it here silently truncated the cache to the
// first 50 channels — anything beyond that never entered scheduling.
func (s *Store) ListChannels(ctx context.Context) ([]*channel.Channel, error) {
	rows, err := s.db.QueryContext(ctx, channelSelect+` ORDER BY c.id`)
	if err != nil {
		return nil, fmt.Errorf("list all channels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var records []*channel.Record
	for rows.Next() {
		rec, err := s.scanChannel(rows)
		if err != nil {
			return nil, fmt.Errorf("list all channels: %w", err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list all channels: %w", err)
	}
	if err := attachKeys(ctx, s.db, records); err != nil {
		return nil, err
	}

	out := make([]*channel.Channel, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.AsChannel())
	}
	return out, nil
}

// ListEnabledAbilities implements channel.Store.
func (s *Store) ListEnabledAbilities(ctx context.Context) (map[int64][]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT channel_id, model FROM abilities WHERE enabled = true ORDER BY channel_id, model`)
	if err != nil {
		return nil, fmt.Errorf("list abilities: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]string)
	for rows.Next() {
		var id int64
		var model string
		if err := rows.Scan(&id, &model); err != nil {
			return nil, err
		}
		out[id] = append(out[id], model)
	}
	return out, rows.Err()
}

// ListEnabledRules implements channel.Store.
func (s *Store) ListEnabledRules(ctx context.Context) (map[int64][]channel.Rule, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, channel_id, rule_type, config, enabled
FROM channel_rules WHERE enabled = true ORDER BY channel_id, id`)
	if err != nil {
		return nil, fmt.Errorf("list rules: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]channel.Rule)
	for rows.Next() {
		var r channel.Rule
		var config []byte
		if err := rows.Scan(&r.ID, &r.ChannelID, &r.Type, &config, &r.Enabled); err != nil {
			return nil, err
		}
		r.Config = config
		out[r.ChannelID] = append(out[r.ChannelID], r)
	}
	return out, rows.Err()
}

// RulesForChannel returns every rule for a channel, enabled or not.
func (s *Store) RulesForChannel(ctx context.Context, channelID int64) ([]channel.Rule, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, channel_id, rule_type, config, enabled
FROM channel_rules WHERE channel_id = $1 ORDER BY id`, channelID)
	if err != nil {
		return nil, fmt.Errorf("list channel rules: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []channel.Rule
	for rows.Next() {
		var r channel.Rule
		var config []byte
		if err := rows.Scan(&r.ID, &r.ChannelID, &r.Type, &config, &r.Enabled); err != nil {
			return nil, err
		}
		r.Config = config
		out = append(out, r)
	}
	return out, rows.Err()
}

// CreateRule inserts a channel rule and records the audit entry.
func (s *Store) CreateRule(ctx context.Context, channelID, createdBy int64, ruleType channel.RuleType, config json.RawMessage, enabled bool, audit channel.AuditEntry) (*channel.Rule, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create rule: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var r channel.Rule
	err = tx.QueryRowContext(ctx, `
INSERT INTO channel_rules (channel_id, rule_type, config, enabled, created_by)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, channel_id, rule_type, config, enabled`,
		channelID, string(ruleType), []byte(config), enabled, createdBy,
	).Scan(&r.ID, &r.ChannelID, &r.Type, &r.Config, &r.Enabled)
	if err != nil {
		return nil, fmt.Errorf("insert rule: %w", err)
	}

	audit.ObjectType = "rule"
	audit.ObjectID = fmt.Sprint(r.ID)
	audit.After = map[string]any{
		"channel_id": channelID,
		"rule_type":  string(ruleType),
		"config":     config,
		"enabled":    enabled,
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create rule: %w", err)
	}
	return &r, nil
}

// UpdateRule changes a rule's config or enabled flag.
func (s *Store) UpdateRule(ctx context.Context, ruleID int64, config json.RawMessage, enabled *bool, audit channel.AuditEntry) (*channel.Rule, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update rule: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var before channel.Rule
	var beforeConfig []byte
	err = tx.QueryRowContext(ctx, `
SELECT id, channel_id, rule_type, config, enabled FROM channel_rules WHERE id = $1 FOR UPDATE`, ruleID,
	).Scan(&before.ID, &before.ChannelID, &before.Type, &beforeConfig, &before.Enabled)
	if err != nil {
		return nil, translateRuleErr(err)
	}

	cfg := []byte(config)
	if len(cfg) == 0 {
		cfg = beforeConfig
	}
	en := before.Enabled
	if enabled != nil {
		en = *enabled
	}

	_, err = tx.ExecContext(ctx, `
UPDATE channel_rules SET config = $2, enabled = $3, updated_at = now() WHERE id = $1`,
		ruleID, cfg, en)
	if err != nil {
		return nil, fmt.Errorf("update rule: %w", err)
	}

	var after channel.Rule
	err = tx.QueryRowContext(ctx, `
SELECT id, channel_id, rule_type, config, enabled FROM channel_rules WHERE id = $1`, ruleID,
	).Scan(&after.ID, &after.ChannelID, &after.Type, &after.Config, &after.Enabled)
	if err != nil {
		return nil, translateRuleErr(err)
	}

	audit.ObjectType = "rule"
	audit.ObjectID = fmt.Sprint(ruleID)
	audit.Before = map[string]any{
		"config":  json.RawMessage(beforeConfig),
		"enabled": before.Enabled,
	}
	audit.After = map[string]any{
		"config":  json.RawMessage(after.Config),
		"enabled": after.Enabled,
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update rule: %w", err)
	}
	return &after, nil
}

// DeleteRule removes a rule and records the audit entry.
func (s *Store) DeleteRule(ctx context.Context, ruleID int64, audit channel.AuditEntry) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin delete rule: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var channelID int64
	var before channel.Rule
	var beforeConfig []byte
	err = tx.QueryRowContext(ctx, `
SELECT id, channel_id, rule_type, config, enabled FROM channel_rules WHERE id = $1 FOR UPDATE`, ruleID,
	).Scan(&before.ID, &before.ChannelID, &before.Type, &beforeConfig, &before.Enabled)
	if err != nil {
		return 0, translateRuleErr(err)
	}
	channelID = before.ChannelID

	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_rules WHERE id = $1`, ruleID); err != nil {
		return 0, fmt.Errorf("delete rule: %w", err)
	}

	audit.ObjectType = "rule"
	audit.ObjectID = fmt.Sprint(ruleID)
	audit.Before = map[string]any{
		"channel_id": channelID,
		"rule_type":  string(before.Type),
		"config":     json.RawMessage(beforeConfig),
		"enabled":    before.Enabled,
	}
	if err := insertAudit(ctx, tx, audit); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit delete rule: %w", err)
	}
	return channelID, nil
}

// RuleByID loads one rule.
func (s *Store) RuleByID(ctx context.Context, ruleID int64) (*channel.Rule, error) {
	var r channel.Rule
	err := s.db.QueryRowContext(ctx, `
SELECT id, channel_id, rule_type, config, enabled FROM channel_rules WHERE id = $1`, ruleID,
	).Scan(&r.ID, &r.ChannelID, &r.Type, &r.Config, &r.Enabled)
	if err != nil {
		return nil, translateRuleErr(err)
	}
	return &r, nil
}

func translateRuleErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return channel.ErrRuleNotFound
	}
	return fmt.Errorf("rule query: %w", err)
}
