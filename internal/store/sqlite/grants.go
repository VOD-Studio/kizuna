package sqlite

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	grantColumns       = `bot, room_id, display_name, functions, all_functions, decided_by, updated_at`
	grantTicketColumns = `bot, room_id, display_name, functions, all_functions, reason, code, status, created_at, expires_at, updated_at`
	grantUseColumns    = `event_id, bot, room_id, function, asked_by, message_id, summary, at`
)

func encodeNames(names []string) string {
	if len(names) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(names) // 字符串切片不会编码失败。
	return string(raw)
}

func decodeNames(raw string) ([]string, error) {
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("decode grant functions: %w", err)
	}
	return out, nil
}

func scanGrant(row interface{ Scan(dest ...any) error }) (store.Grant, error) {
	var (
		g       store.Grant
		names   string
		updated int64
	)
	if err := row.Scan(&g.Bot, &g.RoomID, &g.DisplayName, &names, &g.All, &g.DecidedBy, &updated); err != nil {
		return store.Grant{}, notFound(err)
	}
	g.UpdatedAt = fromMillis(updated)
	var err error
	g.Functions, err = decodeNames(names)
	return g, err
}

func scanGrantTicket(row interface{ Scan(dest ...any) error }) (store.GrantTicket, error) {
	var (
		t                         store.GrantTicket
		names                     string
		created, expires, updated int64
	)
	if err := row.Scan(&t.Bot, &t.RoomID, &t.DisplayName, &names, &t.All, &t.Reason, &t.Code, &t.Status, &created, &expires, &updated); err != nil {
		return store.GrantTicket{}, notFound(err)
	}
	t.CreatedAt, t.ExpiresAt, t.UpdatedAt = fromMillis(created), fromMillis(expires), fromMillis(updated)
	var err error
	t.Functions, err = decodeNames(names)
	return t, err
}

func (t *txn) PutGrant(ctx context.Context, g store.Grant) error {
	if !g.All && len(g.Functions) == 0 {
		_, err := t.tx.ExecContext(ctx, `DELETE FROM bot_grants WHERE bot = ? AND room_id = ?`, g.Bot, g.RoomID)
		return err
	}
	_, err := t.tx.ExecContext(ctx, `INSERT INTO bot_grants (`+grantColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (bot, room_id) DO UPDATE SET display_name = excluded.display_name, functions = excluded.functions,
		all_functions = excluded.all_functions, decided_by = excluded.decided_by, updated_at = excluded.updated_at`,
		g.Bot, g.RoomID, g.DisplayName, encodeNames(g.Functions), g.All, g.DecidedBy, millis(g.UpdatedAt))
	return err
}

func (t *txn) GetGrant(ctx context.Context, bot, roomID string) (store.Grant, error) {
	return scanGrant(t.tx.QueryRowContext(ctx, `SELECT `+grantColumns+` FROM bot_grants WHERE bot = ? AND room_id = ?`, bot, roomID))
}

func (t *txn) ListGrants(ctx context.Context) ([]store.Grant, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+grantColumns+` FROM bot_grants ORDER BY bot, room_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Grant
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (t *txn) PutGrantTicket(ctx context.Context, k store.GrantTicket) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO bot_grant_tickets (`+grantTicketColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (bot, room_id) DO UPDATE SET display_name = excluded.display_name, functions = excluded.functions,
		all_functions = excluded.all_functions, reason = excluded.reason, code = excluded.code, status = excluded.status,
		created_at = excluded.created_at, expires_at = excluded.expires_at, updated_at = excluded.updated_at`,
		k.Bot, k.RoomID, k.DisplayName, encodeNames(k.Functions), k.All, k.Reason, k.Code, k.Status, millis(k.CreatedAt), millis(k.ExpiresAt), millis(k.UpdatedAt))
	return err
}

func (t *txn) GetGrantTicket(ctx context.Context, bot, roomID string) (store.GrantTicket, error) {
	return scanGrantTicket(t.tx.QueryRowContext(ctx, `SELECT `+grantTicketColumns+` FROM bot_grant_tickets WHERE bot = ? AND room_id = ?`, bot, roomID))
}

func (t *txn) ListGrantTickets(ctx context.Context, roomID string) ([]store.GrantTicket, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+grantTicketColumns+` FROM bot_grant_tickets
		WHERE status = 'pending' AND (? = '' OR room_id = ?) ORDER BY created_at, bot`, roomID, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.GrantTicket
	for rows.Next() {
		k, err := scanGrantTicket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (t *txn) InsertGrantUse(ctx context.Context, u store.GrantUse) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO bot_grant_uses (`+grantUseColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		u.EventID, u.Bot, u.RoomID, u.Function, u.AskedBy, u.MessageID, u.Summary, millis(u.At))
	return err
}

func (t *txn) CountGrantUses(ctx context.Context, messageID string) (int, error) {
	var n int
	err := t.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM bot_grant_uses WHERE message_id = ?`, messageID).Scan(&n)
	return n, err
}

func (t *txn) ListGrantUses(ctx context.Context, bot string, limit int) ([]store.GrantUse, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+grantUseColumns+` FROM bot_grant_uses WHERE bot = ? ORDER BY at DESC, event_id DESC LIMIT ?`, bot, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.GrantUse
	for rows.Next() {
		var (
			u  store.GrantUse
			at int64
		)
		if err := rows.Scan(&u.EventID, &u.Bot, &u.RoomID, &u.Function, &u.AskedBy, &u.MessageID, &u.Summary, &at); err != nil {
			return nil, err
		}
		u.At = fromMillis(at)
		out = append(out, u)
	}
	return out, rows.Err()
}
