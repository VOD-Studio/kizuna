package sqlite

import (
	"context"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

const knockColumns = `direction, knock_id, room_id, peer, user_id, display_name, is_bot, reason, status, result_reason,
	created_at, expires_at, updated_at, notify, attempts, next_attempt_at`

func scanKnock(row interface{ Scan(dest ...any) error }) (store.Knock, error) {
	var (
		k                                  store.Knock
		isBot, notify                      int
		created, expires, updated, attempt int64
	)
	err := row.Scan(&k.Direction, &k.ID, &k.RoomID, &k.Peer, &k.UserID, &k.DisplayName, &isBot, &k.Reason, &k.Status, &k.ResultReason,
		&created, &expires, &updated, &notify, &k.Attempts, &attempt)
	if err != nil {
		return store.Knock{}, notFound(err)
	}
	k.IsBot, k.Notify = isBot == 1, notify == 1
	k.CreatedAt, k.ExpiresAt, k.UpdatedAt, k.NextAttemptAt = fromMillis(created), fromMillis(expires), fromMillis(updated), fromMillis(attempt)
	return k, nil
}

func (t *txn) listKnocks(ctx context.Context, query string, args ...any) ([]store.Knock, error) {
	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Knock
	for rows.Next() {
		k, err := scanKnock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (t *txn) UpsertKnock(ctx context.Context, k store.Knock) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO knocks (`+knockColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (direction, knock_id) DO UPDATE SET status = excluded.status, result_reason = excluded.result_reason,
			updated_at = excluded.updated_at, notify = excluded.notify, attempts = excluded.attempts, next_attempt_at = excluded.next_attempt_at`,
		k.Direction, k.ID, k.RoomID, k.Peer, k.UserID, k.DisplayName, boolInt(k.IsBot), k.Reason, k.Status, k.ResultReason,
		millis(k.CreatedAt), millis(k.ExpiresAt), millis(k.UpdatedAt), boolInt(k.Notify), k.Attempts, millis(k.NextAttemptAt))
	if isUniqueViolation(err) {
		return store.ErrConflict
	}
	return err
}

func (t *txn) GetKnock(ctx context.Context, dir store.KnockDirection, id string) (store.Knock, error) {
	return scanKnock(t.tx.QueryRowContext(ctx, `SELECT `+knockColumns+` FROM knocks WHERE direction = ? AND knock_id = ?`, dir, id))
}

func (t *txn) GetPendingKnock(ctx context.Context, dir store.KnockDirection, roomID, userID string) (store.Knock, error) {
	return scanKnock(t.tx.QueryRowContext(ctx, `SELECT `+knockColumns+` FROM knocks
		WHERE direction = ? AND room_id = ? AND user_id = ? AND status = 'pending'`, dir, roomID, userID))
}

func (t *txn) ListExpiredKnocks(ctx context.Context, dir store.KnockDirection, before time.Time, limit int) ([]store.Knock, error) {
	return t.listKnocks(ctx, `SELECT `+knockColumns+` FROM knocks
		WHERE status = 'pending' AND direction = ? AND expires_at <= ? ORDER BY expires_at LIMIT ?`, dir, millis(before), limit)
}

func (t *txn) ListKnocksToNotify(ctx context.Context, now time.Time, limit int) ([]store.Knock, error) {
	return t.listKnocks(ctx, `SELECT `+knockColumns+` FROM knocks
		WHERE notify = 1 AND next_attempt_at <= ? ORDER BY next_attempt_at LIMIT ?`, millis(now), limit)
}

func (t *txn) DeleteSettledKnocks(ctx context.Context, before time.Time) (int, error) {
	res, err := t.tx.ExecContext(ctx, `DELETE FROM knocks WHERE status <> 'pending' AND notify = 0 AND updated_at < ?`, millis(before))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
