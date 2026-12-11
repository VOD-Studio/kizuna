package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

func (t *txn) DeleteOutboxSeen(ctx context.Context, eventID string) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM outbox_seen WHERE event_id = ?`, eventID)
	return err
}

func (t *txn) UsersShareRoom(ctx context.Context, userA, userB string) (bool, error) {
	var one int
	err := t.tx.QueryRowContext(ctx, `SELECT 1 FROM members a
		JOIN members b ON a.room_id = b.room_id
		JOIN rooms r ON r.room_id = a.room_id
		WHERE a.user_id = ?1 AND a.active = 1
		  AND b.user_id = ?2 AND b.active = 1
		  AND r.state = 'active'
		LIMIT 1`, userA, userB).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (t *txn) ListUserRooms(ctx context.Context, userID string) ([]string, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT m.room_id FROM members m
		JOIN rooms r ON r.room_id = m.room_id
		WHERE m.user_id = ? AND m.active = 1 AND r.state = 'active'
		ORDER BY m.room_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (t *txn) ListUserPeers(ctx context.Context, userID, selfDomain string, activeOnly bool) ([]string, error) {
	query := `SELECT DISTINCT domain FROM (
		SELECT r.owner_domain AS domain FROM members m
			JOIN rooms r ON r.room_id = m.room_id
			WHERE m.user_id = ?1 AND (?2 = 0 OR (m.active = 1 AND r.state = 'active'))
		UNION
		SELECT rs.server AS domain FROM members m
			JOIN rooms r ON r.room_id = m.room_id
			JOIN room_servers rs ON rs.room_id = m.room_id
			WHERE m.user_id = ?1 AND (?2 = 0 OR (m.active = 1 AND r.state = 'active' AND rs.until_seq = 0))
		UNION
		SELECT m2.user_domain AS domain FROM members m
			JOIN rooms r ON r.room_id = m.room_id
			JOIN members m2 ON m2.room_id = m.room_id
			WHERE m.user_id = ?1 AND (?2 = 0 OR (m.active = 1 AND m2.active = 1 AND r.state = 'active'))
	) WHERE domain <> '' AND domain <> ?3 ORDER BY domain`
	rows, err := t.tx.QueryContext(ctx, query, userID, boolInt(activeOnly), selfDomain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (t *txn) DeleteRoomSubmits(ctx context.Context, roomID string) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM submit_queue WHERE room_id = ?`, roomID)
	return err
}

func (t *txn) GetDeadLetter(ctx context.Context, id int64) (store.DeadLetter, error) {
	var (
		dl        store.DeadLetter
		createdAt int64
	)
	err := t.tx.QueryRowContext(ctx, `SELECT id, kind, room_id, event_id, peer, code, message, body, created_at
		FROM dead_letters WHERE id = ?`, id).
		Scan(&dl.ID, &dl.Kind, &dl.RoomID, &dl.EventID, &dl.Peer, &dl.Code, &dl.Message, &dl.Body, &createdAt)
	if err != nil {
		return store.DeadLetter{}, notFound(err)
	}
	dl.CreatedAt = fromMillis(createdAt)
	return dl, nil
}

func (t *txn) DeleteDeadLetter(ctx context.Context, id int64) error {
	res, err := t.tx.ExecContext(ctx, `DELETE FROM dead_letters WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (t *txn) CountDeadLetters(ctx context.Context) (int, error) {
	var n int
	err := t.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dead_letters`).Scan(&n)
	return n, err
}

func (t *txn) EnqueueUserDelivery(ctx context.Context, item store.UserDelivery) error {
	_, err := t.tx.ExecContext(ctx, `INSERT OR IGNORE INTO user_deliveries (peer, event_id, body, attempts, next_attempt_at, last_error, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		item.Peer, item.EventID, item.Body, item.Attempts, millis(item.NextAttemptAt), item.LastError, millis(item.CreatedAt))
	return err
}

func (t *txn) ListDueUserDeliveries(ctx context.Context, peer string, now time.Time, limit int) ([]store.UserDelivery, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT id, peer, event_id, body, attempts, next_attempt_at, last_error, created_at
		FROM user_deliveries WHERE peer = ? AND next_attempt_at <= ? ORDER BY id LIMIT ?`, peer, millis(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.UserDelivery
	for rows.Next() {
		var (
			u               store.UserDelivery
			nextAt, created int64
		)
		if err := rows.Scan(&u.ID, &u.Peer, &u.EventID, &u.Body, &u.Attempts, &nextAt, &u.LastError, &created); err != nil {
			return nil, err
		}
		u.NextAttemptAt, u.CreatedAt = fromMillis(nextAt), fromMillis(created)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (t *txn) UpdateUserDelivery(ctx context.Context, item store.UserDelivery) error {
	_, err := t.tx.ExecContext(ctx, `UPDATE user_deliveries SET attempts = ?, next_attempt_at = ?, last_error = ? WHERE id = ?`,
		item.Attempts, millis(item.NextAttemptAt), item.LastError, item.ID)
	return err
}

func (t *txn) DeleteUserDelivery(ctx context.Context, id int64) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM user_deliveries WHERE id = ?`, id)
	return err
}

// --- PollRepo ---

func (t *txn) InsertPoll(ctx context.Context, p store.Poll) error {
	_, err := t.tx.ExecContext(ctx, `INSERT OR IGNORE INTO polls (poll_id, room_id, creator, question, options_json, multi_select, closes_at, closed, closed_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.PollID, p.RoomID, p.Creator, p.Question, p.OptionsJSON, boolInt(p.MultiSelect), millis(p.ClosesAt), boolInt(p.Closed), millis(p.ClosedAt), millis(p.CreatedAt))
	return err
}

func (t *txn) GetPoll(ctx context.Context, pollID string) (store.Poll, error) {
	var (
		p                             store.Poll
		multi, closed                 int
		closesAt, closedAt, createdAt int64
	)
	err := t.tx.QueryRowContext(ctx, `SELECT poll_id, room_id, creator, question, options_json, multi_select, closes_at, closed, closed_at, created_at
		FROM polls WHERE poll_id = ?`, pollID).
		Scan(&p.PollID, &p.RoomID, &p.Creator, &p.Question, &p.OptionsJSON, &multi, &closesAt, &closed, &closedAt, &createdAt)
	if err != nil {
		return store.Poll{}, notFound(err)
	}
	p.MultiSelect, p.Closed = multi == 1, closed == 1
	p.ClosesAt, p.ClosedAt, p.CreatedAt = fromMillis(closesAt), fromMillis(closedAt), fromMillis(createdAt)
	return p, nil
}

func (t *txn) ClosePoll(ctx context.Context, pollID string, closedAt time.Time) error {
	_, err := t.tx.ExecContext(ctx, `UPDATE polls SET closed = 1, closed_at = ? WHERE poll_id = ?`, millis(closedAt), pollID)
	return err
}

func (t *txn) UpsertPollVote(ctx context.Context, v store.PollVote) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO poll_votes (poll_id, voter, options_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (poll_id, voter) DO UPDATE SET options_json = excluded.options_json, updated_at = excluded.updated_at`,
		v.PollID, v.Voter, v.OptionsJSON, millis(v.UpdatedAt))
	return err
}

func (t *txn) ListPollVotes(ctx context.Context, pollID string) ([]store.PollVote, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT poll_id, voter, options_json, updated_at FROM poll_votes WHERE poll_id = ? ORDER BY voter`, pollID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PollVote
	for rows.Next() {
		var (
			v         store.PollVote
			updatedAt int64
		)
		if err := rows.Scan(&v.PollID, &v.Voter, &v.OptionsJSON, &updatedAt); err != nil {
			return nil, err
		}
		v.UpdatedAt = fromMillis(updatedAt)
		out = append(out, v)
	}
	return out, rows.Err()
}

// --- GovernanceRepo ---

func (t *txn) UpsertBlock(ctx context.Context, b store.Block) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO blocks (kind, target, reason, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (kind, target) DO UPDATE SET reason = excluded.reason, created_at = excluded.created_at`,
		string(b.Kind), b.Target, b.Reason, millis(b.CreatedAt))
	return err
}

func (t *txn) ListExpiredOpenPolls(ctx context.Context, now time.Time) ([]store.Poll, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT p.poll_id, p.room_id, p.creator, p.question, p.options_json, p.multi_select, p.closes_at, p.closed, p.closed_at, p.created_at
		FROM polls p JOIN rooms r ON r.room_id = p.room_id
		WHERE r.role = 'owner' AND r.state = 'active' AND p.closed = 0 AND p.closes_at > 0 AND p.closes_at <= ?
		ORDER BY p.closes_at`, millis(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Poll
	for rows.Next() {
		var (
			p                             store.Poll
			multi, closed                 int
			closesAt, closedAt, createdAt int64
		)
		if err := rows.Scan(&p.PollID, &p.RoomID, &p.Creator, &p.Question, &p.OptionsJSON, &multi, &closesAt, &closed, &closedAt, &createdAt); err != nil {
			return nil, err
		}
		p.MultiSelect, p.Closed = multi == 1, closed == 1
		p.ClosesAt, p.ClosedAt, p.CreatedAt = fromMillis(closesAt), fromMillis(closedAt), fromMillis(createdAt)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (t *txn) DeleteBlock(ctx context.Context, kind store.BlockKind, target string) error {
	res, err := t.tx.ExecContext(ctx, `DELETE FROM blocks WHERE kind = ? AND target = ?`, string(kind), target)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (t *txn) IsBlocked(ctx context.Context, kind store.BlockKind, target string) (bool, error) {
	var one int
	err := t.tx.QueryRowContext(ctx, `SELECT 1 FROM blocks WHERE kind = ? AND target = ?`, string(kind), target).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (t *txn) ListBlocks(ctx context.Context) ([]store.Block, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT kind, target, reason, created_at FROM blocks ORDER BY kind, target`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Block
	for rows.Next() {
		var (
			b         store.Block
			kind      string
			createdAt int64
		)
		if err := rows.Scan(&kind, &b.Target, &b.Reason, &createdAt); err != nil {
			return nil, err
		}
		b.Kind, b.CreatedAt = store.BlockKind(kind), fromMillis(createdAt)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (t *txn) UpsertDynamicPeer(ctx context.Context, p store.DynamicPeer) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO dynamic_peers (domain, endpoint, allow_insecure_http, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (domain) DO UPDATE SET endpoint = excluded.endpoint, allow_insecure_http = excluded.allow_insecure_http`,
		p.Domain, p.Endpoint, boolInt(p.AllowInsecureHTTP), millis(p.CreatedAt))
	return err
}

func (t *txn) DeleteDynamicPeer(ctx context.Context, domain string) error {
	res, err := t.tx.ExecContext(ctx, `DELETE FROM dynamic_peers WHERE domain = ?`, domain)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (t *txn) ListDynamicPeers(ctx context.Context) ([]store.DynamicPeer, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT domain, endpoint, allow_insecure_http, created_at FROM dynamic_peers ORDER BY domain`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DynamicPeer
	for rows.Next() {
		var (
			p        store.DynamicPeer
			insecure int
			created  int64
		)
		if err := rows.Scan(&p.Domain, &p.Endpoint, &insecure, &created); err != nil {
			return nil, err
		}
		p.AllowInsecureHTTP, p.CreatedAt = insecure == 1, fromMillis(created)
		out = append(out, p)
	}
	return out, rows.Err()
}
