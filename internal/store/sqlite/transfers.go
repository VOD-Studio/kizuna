package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

const transferColumns = `room_id, direction, peer, target, actor, servers, state, import_cursor, code, detail, attempts, next_attempt_at, created_at, updated_at`

func scanTransfer(row interface{ Scan(dest ...any) error }) (store.Transfer, error) {
	var (
		tr                     store.Transfer
		servers                string
		next, created, updated int64
	)
	if err := row.Scan(&tr.RoomID, &tr.Direction, &tr.Peer, &tr.Target, &tr.Actor, &servers, &tr.State, &tr.Cursor,
		&tr.Code, &tr.Detail, &tr.Attempts, &next, &created, &updated); err != nil {
		return store.Transfer{}, notFound(err)
	}
	if err := json.Unmarshal([]byte(servers), &tr.Servers); err != nil {
		return store.Transfer{}, fmt.Errorf("decode transfer servers of %s: %w", tr.RoomID, err)
	}
	tr.NextAttemptAt, tr.CreatedAt, tr.UpdatedAt = fromMillis(next), fromMillis(created), fromMillis(updated)
	return tr, nil
}

func (t *txn) UpsertTransfer(ctx context.Context, tr store.Transfer) error {
	servers, err := json.Marshal(append([]string{}, tr.Servers...))
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(ctx, `INSERT INTO room_transfers (`+transferColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (room_id, direction) DO UPDATE SET peer = excluded.peer, target = excluded.target, actor = excluded.actor,
			servers = excluded.servers, state = excluded.state, import_cursor = excluded.import_cursor, code = excluded.code,
			detail = excluded.detail, attempts = excluded.attempts, next_attempt_at = excluded.next_attempt_at,
			created_at = excluded.created_at, updated_at = excluded.updated_at`,
		tr.RoomID, tr.Direction, tr.Peer, tr.Target, tr.Actor, string(servers), tr.State, tr.Cursor, tr.Code, tr.Detail,
		tr.Attempts, millis(tr.NextAttemptAt), millis(tr.CreatedAt), millis(tr.UpdatedAt))
	return err
}

func (t *txn) GetTransfer(ctx context.Context, roomID string, dir store.TransferDirection) (store.Transfer, error) {
	return scanTransfer(t.tx.QueryRowContext(ctx, `SELECT `+transferColumns+` FROM room_transfers WHERE room_id = ? AND direction = ?`, roomID, dir))
}

func (t *txn) ListTransfers(ctx context.Context) ([]store.Transfer, error) {
	return t.queryTransfers(ctx, `SELECT `+transferColumns+` FROM room_transfers ORDER BY created_at, room_id, direction`)
}

func (t *txn) ListDueTransfers(ctx context.Context, now time.Time) ([]store.Transfer, error) {
	return t.queryTransfers(ctx, `SELECT `+transferColumns+` FROM room_transfers
		WHERE state IN ('preparing', 'importing') AND next_attempt_at <= ? ORDER BY created_at, room_id`, millis(now))
}

func (t *txn) queryTransfers(ctx context.Context, query string, args ...any) ([]store.Transfer, error) {
	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Transfer
	for rows.Next() {
		tr, err := scanTransfer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tr)
	}
	return out, rows.Err()
}

func (t *txn) DeleteTransfer(ctx context.Context, roomID string, dir store.TransferDirection) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM room_transfers WHERE room_id = ? AND direction = ?`, roomID, dir)
	return err
}

func (t *txn) DeleteStaleInboundTransfers(ctx context.Context, before time.Time) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM room_transfers WHERE direction = 'in' AND updated_at < ?`, millis(before))
	return err
}

func (t *txn) CountEvents(ctx context.Context, roomID string, toSeq int64) (valid, invalid int64, err error) {
	err = t.tx.QueryRowContext(ctx, `SELECT COUNT(*) - COALESCE(SUM(invalid), 0), COALESCE(SUM(invalid), 0)
		FROM room_events WHERE room_id = ? AND seq <= ?`, roomID, toSeq).Scan(&valid, &invalid)
	return valid, invalid, err
}

func (t *txn) ReassignSubmits(ctx context.Context, roomID, owner string) (int, error) {
	res, err := t.tx.ExecContext(ctx, `UPDATE submit_queue SET owner = ?, attempts = 0, next_attempt_at = 0, last_error = ''
		WHERE room_id = ? AND owner <> ?`, owner, roomID, owner)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (t *txn) ListRoomPendingKnocks(ctx context.Context, dir store.KnockDirection, roomID string) ([]store.Knock, error) {
	return t.listKnocks(ctx, `SELECT `+knockColumns+` FROM knocks WHERE direction = ? AND room_id = ? AND status = 'pending'`, dir, roomID)
}
