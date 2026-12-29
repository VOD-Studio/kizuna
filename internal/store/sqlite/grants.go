package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	grantColumns       = `bot, room_id, function, revision, display_name, decided_by, card_id, expires_at, updated_at, delegated, automated, grant_id`
	grantTicketColumns = `bot, room_id, display_name, functions, reason, requested_by, card_id, status, created_at, expires_at, updated_at`
	botCallColumns     = `call_id, bot, room_id, function, arguments, message_id, asked_by, card_id, status, summary, note, created_at, updated_at, grant_id, authority, confirmation_id`
	cardColumns        = `card_id, room_id, bot, content, status, action, answered_by, answer_values, expires_at, next_at, created_at, updated_at`
)

type scanner interface{ Scan(dest ...any) error }

// queryAll 逐行扫描查询结果。
func queryAll[T any](ctx context.Context, t *txn, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanGrant(row scanner) (store.Grant, error) {
	var (
		g                store.Grant
		expires, updated int64
	)
	if err := row.Scan(&g.Bot, &g.RoomID, &g.Function, &g.Revision, &g.DisplayName, &g.DecidedBy, &g.CardID, &expires, &updated, &g.Delegated, &g.Automated, &g.ID); err != nil {
		return store.Grant{}, notFound(err)
	}
	g.ExpiresAt, g.UpdatedAt = fromMillis(expires), fromMillis(updated)
	return g, nil
}

func scanGrantTicket(row scanner) (store.GrantTicket, error) {
	var (
		t                         store.GrantTicket
		functions                 string
		created, expires, updated int64
	)
	if err := row.Scan(&t.Bot, &t.RoomID, &t.DisplayName, &functions, &t.Reason, &t.RequestedBy, &t.CardID, &t.Status, &created, &expires, &updated); err != nil {
		return store.GrantTicket{}, notFound(err)
	}
	t.CreatedAt, t.ExpiresAt, t.UpdatedAt = fromMillis(created), fromMillis(expires), fromMillis(updated)
	if err := json.Unmarshal([]byte(functions), &t.Functions); err != nil {
		return store.GrantTicket{}, fmt.Errorf("decode grant functions: %w", err)
	}
	return t, nil
}

func scanBotCall(row scanner) (store.BotCall, error) {
	var (
		c                store.BotCall
		created, updated int64
	)
	if err := row.Scan(&c.ID, &c.Bot, &c.RoomID, &c.Function, &c.Arguments, &c.MessageID, &c.AskedBy, &c.CardID, &c.Status, &c.Summary, &c.Note, &created, &updated, &c.GrantID, &c.Authority, &c.ConfirmationID); err != nil {
		return store.BotCall{}, notFound(err)
	}
	c.CreatedAt, c.UpdatedAt = fromMillis(created), fromMillis(updated)
	return c, nil
}

func scanCard(row scanner) (store.Card, error) {
	var (
		c                               store.Card
		expires, next, created, updated int64
	)
	if err := row.Scan(&c.ID, &c.RoomID, &c.Bot, &c.Content, &c.Status, &c.Action, &c.AnsweredBy, &c.Values, &expires, &next, &created, &updated); err != nil {
		return store.Card{}, notFound(err)
	}
	c.ExpiresAt, c.NextAt, c.CreatedAt, c.UpdatedAt = fromMillis(expires), fromMillis(next), fromMillis(created), fromMillis(updated)
	return c, nil
}

func (t *txn) PutGrant(ctx context.Context, g store.Grant) error {
	_, err := t.tx.ExecContext(ctx, `INSERT OR REPLACE INTO bot_grants (`+grantColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, hex(randomblob(16)))`,
		g.Bot, g.RoomID, g.Function, g.Revision, g.DisplayName, g.DecidedBy, g.CardID, millis(g.ExpiresAt), millis(g.UpdatedAt), g.Delegated, g.Automated)
	return err
}

func (t *txn) DeleteGrant(ctx context.Context, bot, roomID, function string) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM bot_grants WHERE bot = ? AND room_id = ? AND function = ?`, bot, roomID, function)
	return err
}

func (t *txn) ListGrants(ctx context.Context, bot string) ([]store.Grant, error) {
	return queryAll(ctx, t, scanGrant, `SELECT `+grantColumns+` FROM bot_grants WHERE ? = '' OR bot = ? ORDER BY bot, room_id, function`, bot, bot)
}

func (t *txn) PutGrantTicket(ctx context.Context, k store.GrantTicket) error {
	functions, err := json.Marshal(k.Functions)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(ctx, `INSERT OR REPLACE INTO bot_grant_tickets (`+grantTicketColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.Bot, k.RoomID, k.DisplayName, string(functions), k.Reason, k.RequestedBy, k.CardID, k.Status, millis(k.CreatedAt), millis(k.ExpiresAt), millis(k.UpdatedAt))
	return err
}

func (t *txn) GetGrantTicket(ctx context.Context, bot, roomID string) (store.GrantTicket, error) {
	return scanGrantTicket(t.tx.QueryRowContext(ctx, `SELECT `+grantTicketColumns+` FROM bot_grant_tickets WHERE bot = ? AND room_id = ?`, bot, roomID))
}

func (t *txn) GetGrantTicketByCard(ctx context.Context, cardID string) (store.GrantTicket, error) {
	return scanGrantTicket(t.tx.QueryRowContext(ctx, `SELECT `+grantTicketColumns+` FROM bot_grant_tickets WHERE card_id = ? AND card_id <> ''`, cardID))
}

func (t *txn) ListGrantTickets(ctx context.Context) ([]store.GrantTicket, error) {
	return queryAll(ctx, t, scanGrantTicket, `SELECT `+grantTicketColumns+` FROM bot_grant_tickets WHERE status = 'pending' ORDER BY created_at, bot, room_id`)
}

func (t *txn) PutBotCall(ctx context.Context, c store.BotCall) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO bot_calls (`+botCallColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (call_id) DO UPDATE SET arguments = excluded.arguments, status = excluded.status, note = excluded.note, updated_at = excluded.updated_at, confirmation_id = excluded.confirmation_id`,
		c.ID, c.Bot, c.RoomID, c.Function, c.Arguments, c.MessageID, c.AskedBy, c.CardID, c.Status, c.Summary, c.Note, millis(c.CreatedAt), millis(c.UpdatedAt), c.GrantID, c.Authority, c.ConfirmationID)
	return err
}

func (t *txn) GetBotCall(ctx context.Context, id string) (store.BotCall, error) {
	return scanBotCall(t.tx.QueryRowContext(ctx, `SELECT `+botCallColumns+` FROM bot_calls WHERE call_id = ?`, id))
}

func (t *txn) GetBotCallByCard(ctx context.Context, cardID string) (store.BotCall, error) {
	return scanBotCall(t.tx.QueryRowContext(ctx, `SELECT `+botCallColumns+` FROM bot_calls WHERE (card_id = ? AND card_id <> '') OR (confirmation_id = ? AND confirmation_id <> '')`, cardID, cardID))
}

func (t *txn) CountBotCalls(ctx context.Context, messageID string) (direct, cards int, err error) {
	err = t.tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(card_id = ''), 0), COALESCE(SUM(card_id <> ''), 0) FROM bot_calls WHERE message_id = ?`, messageID).Scan(&direct, &cards)
	return direct, cards, err
}

func (t *txn) CountRecentAutoCalls(ctx context.Context, roomID, bot, function string, since time.Time) (int, error) {
	var count int
	err := t.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM bot_calls WHERE room_id = ? AND bot = ? AND function = ? AND authority = 'auto' AND created_at >= ?`,
		roomID, bot, function, millis(since)).Scan(&count)
	return count, err
}

func (t *txn) ListBotCalls(ctx context.Context, bot string, limit int) ([]store.BotCall, error) {
	return queryAll(ctx, t, scanBotCall, `SELECT `+botCallColumns+` FROM bot_calls WHERE bot = ? ORDER BY updated_at DESC, call_id DESC LIMIT ?`, bot, limit)
}

func (t *txn) ListCallBots(ctx context.Context) ([]string, error) {
	return queryAll(ctx, t, func(row scanner) (bot string, err error) { return bot, row.Scan(&bot) }, `SELECT DISTINCT bot FROM bot_calls ORDER BY bot`)
}

func (t *txn) PutCard(ctx context.Context, c store.Card) error {
	_, err := t.tx.ExecContext(ctx, `INSERT OR REPLACE INTO cards (`+cardColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.RoomID, c.Bot, c.Content, c.Status, c.Action, c.AnsweredBy, c.Values, millis(c.ExpiresAt), millis(c.NextAt), millis(c.CreatedAt), millis(c.UpdatedAt))
	return err
}

func (t *txn) GetCard(ctx context.Context, id string) (store.Card, error) {
	return scanCard(t.tx.QueryRowContext(ctx, `SELECT `+cardColumns+` FROM cards WHERE card_id = ?`, id))
}

func (t *txn) ListOpenCards(ctx context.Context, roomID string, filter store.OpenCardFilter) ([]store.Card, error) {
	query := `SELECT ` + cardColumns + ` FROM cards WHERE room_id = ? AND status IN ('pending', 'answering')`
	args := []any{roomID}
	if filter.Bot != "" {
		query += ` AND bot = ?`
		args = append(args, filter.Bot)
	}
	if filter.RedactedID != "" {
		// 审批通过后，主卡已答复，操作仍是 pending。只取主卡，关闭时会联动本人确认卡。
		query += ` AND card_id IN (SELECT ? UNION ALL SELECT card_id FROM bot_calls WHERE message_id = ? AND status = 'pending')`
		args = append(args, filter.RedactedID, filter.RedactedID)
	}
	return queryAll(ctx, t, scanCard, query+` ORDER BY created_at, card_id`, args...)
}

func (t *txn) ListExpiredCards(ctx context.Context, now time.Time) ([]store.Card, error) {
	return queryAll(ctx, t, scanCard, `SELECT `+cardColumns+` FROM cards WHERE status = 'pending' AND expires_at <= ? ORDER BY expires_at, card_id`, millis(now))
}

func (t *txn) ListDueCards(ctx context.Context, now time.Time) ([]store.Card, error) {
	// 已批准的单次申请等本人确认，由关联卡了结，不是待执行任务。
	return queryAll(ctx, t, scanCard, `SELECT `+cardColumns+` FROM cards WHERE status = 'answering' AND next_at > 0 AND next_at <= ? ORDER BY next_at, card_id`, millis(now))
}
