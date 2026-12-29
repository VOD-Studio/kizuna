package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

// --- KVRepo ---

func (t *txn) GetKV(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := t.tx.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (t *txn) SetKV(ctx context.Context, key, value string) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO kv (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (t *txn) MarkOutboxSeen(ctx context.Context, eventID string, now time.Time) (bool, error) {
	res, err := t.tx.ExecContext(ctx, `INSERT OR IGNORE INTO outbox_seen (event_id, seen_at) VALUES (?, ?)`, eventID, millis(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// --- RoomRepo ---

const roomColumns = `room_id, role, owner_domain, kind, name, topic, avatar_media_id, profile_seq,
	join_rule, listed, bot_admission, access_seq, state, last_seq, base_seq, applied_seq,
	apply_attempts, apply_next_at, apply_error, backfill_needed, backfill_attempts, backfill_next_at, created_at, updated_at,
	pins, pins_seq, predecessor, successor`

func scanRoom(row interface{ Scan(...any) error }) (store.Room, error) {
	var (
		r                                        store.Room
		role, state, pins                        string
		listed, botAdmission, backfillNeeded     int
		applyNext, backfillNext, created, update int64
	)
	err := row.Scan(&r.ID, &role, &r.OwnerDomain, &r.Kind, &r.Name, &r.Topic, &r.AvatarMediaID, &r.ProfileSeq,
		&r.JoinRule, &listed, &botAdmission, &r.AccessSeq, &state, &r.LastSeq, &r.BaseSeq, &r.AppliedSeq,
		&r.ApplyAttempts, &applyNext, &r.ApplyError, &backfillNeeded, &r.BackfillAttempts, &backfillNext, &created, &update,
		&pins, &r.PinsSeq, &r.Predecessor, &r.Successor)
	if err != nil {
		return store.Room{}, notFound(err)
	}
	if err := json.Unmarshal([]byte(pins), &r.Pins); err != nil {
		return store.Room{}, fmt.Errorf("decode pins of room %s: %w", r.ID, err)
	}
	if r.JoinRule == "" {
		r.JoinRule = "invite"
	}
	r.Listed = listed == 1
	r.BotAdmission = botAdmission == 1
	r.Role = store.Role(role)
	r.State = store.RoomState(state)
	r.ApplyNextAt = fromMillis(applyNext)
	r.BackfillNeeded = backfillNeeded == 1
	r.BackfillNextAt = fromMillis(backfillNext)
	r.CreatedAt = fromMillis(created)
	r.UpdatedAt = fromMillis(update)
	return r, nil
}

func (t *txn) GetRoom(ctx context.Context, roomID string) (store.Room, error) {
	return scanRoom(t.tx.QueryRowContext(ctx, `SELECT `+roomColumns+` FROM rooms WHERE room_id = ?`, roomID))
}

func (t *txn) InsertRoom(ctx context.Context, r store.Room) error {
	joinRule := r.JoinRule
	if joinRule == "" {
		joinRule = "invite"
	}
	_, err := t.tx.ExecContext(ctx, `INSERT INTO rooms (`+roomColumns+`) VALUES (?`+strings.Repeat(", ?", 27)+`)`,
		r.ID, string(r.Role), r.OwnerDomain, r.Kind, r.Name, r.Topic, r.AvatarMediaID, r.ProfileSeq,
		joinRule, boolInt(r.Listed), boolInt(r.BotAdmission), r.AccessSeq, string(r.State), r.LastSeq, r.BaseSeq, r.AppliedSeq,
		r.ApplyAttempts, millis(r.ApplyNextAt), r.ApplyError, boolInt(r.BackfillNeeded), r.BackfillAttempts, millis(r.BackfillNextAt),
		millis(r.CreatedAt), millis(r.UpdatedAt), jsonList(r.Pins), r.PinsSeq, r.Predecessor, r.Successor)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: room %s exists", store.ErrConflict, r.ID)
	}
	return err
}

func (t *txn) UpdateRoom(ctx context.Context, r store.Room) error {
	joinRule := r.JoinRule
	if joinRule == "" {
		joinRule = "invite"
	}
	res, err := t.tx.ExecContext(ctx, `UPDATE rooms SET role = ?, owner_domain = ?, kind = ?, name = ?,
		topic = ?, avatar_media_id = ?, profile_seq = ?, join_rule = ?, listed = ?, bot_admission = ?, access_seq = ?,
		state = ?, last_seq = ?, base_seq = ?, applied_seq = ?, apply_attempts = ?, apply_next_at = ?, apply_error = ?,
		backfill_needed = ?, backfill_attempts = ?, backfill_next_at = ?, updated_at = ?,
		pins = ?, pins_seq = ?, predecessor = ?, successor = ? WHERE room_id = ?`,
		string(r.Role), r.OwnerDomain, r.Kind, r.Name,
		r.Topic, r.AvatarMediaID, r.ProfileSeq, joinRule, boolInt(r.Listed), boolInt(r.BotAdmission), r.AccessSeq,
		string(r.State), r.LastSeq, r.BaseSeq, r.AppliedSeq,
		r.ApplyAttempts, millis(r.ApplyNextAt), r.ApplyError, boolInt(r.BackfillNeeded), r.BackfillAttempts,
		millis(r.BackfillNextAt), millis(r.UpdatedAt), jsonList(r.Pins), r.PinsSeq, r.Predecessor, r.Successor, r.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// jsonList 把字符串列表编码为 JSON 数组；nil 编码为 []。
func jsonList(items []string) string {
	raw, _ := json.Marshal(append([]string{}, items...))
	return string(raw)
}

func (t *txn) queryRooms(ctx context.Context, query string, args ...any) ([]store.Room, error) {
	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Room
	for rows.Next() {
		r, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (t *txn) ListRooms(ctx context.Context) ([]store.Room, error) {
	return t.queryRooms(ctx, `SELECT `+roomColumns+` FROM rooms ORDER BY room_id`)
}

func (t *txn) ListDirectoryRooms(ctx context.Context, after string, limit int) ([]store.Room, error) {
	return t.queryRooms(ctx, `SELECT `+roomColumns+` FROM rooms
		WHERE role = 'owner' AND state = 'active' AND kind = 'group' AND listed = 1 AND room_id > ? ORDER BY room_id LIMIT ?`, after, limit)
}

func (t *txn) CountActiveMembers(ctx context.Context, roomID string) (int64, error) {
	var n int64
	err := t.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM members WHERE room_id = ? AND active = 1`, roomID).Scan(&n)
	return n, err
}

func (t *txn) ListRoomsToApply(ctx context.Context, now time.Time) ([]store.Room, error) {
	// 已归档房间仍须把已落库的尾部事件（包括触发归档的 kizuna.room.unfederate）应用到本地站点，
	// 完成后 applied_seq == last_seq，且归档房间不会再增长 last_seq。
	return t.queryRooms(ctx, `SELECT `+roomColumns+` FROM rooms
		WHERE applied_seq < last_seq AND apply_next_at <= ? ORDER BY updated_at`, millis(now))
}

func (t *txn) ListRoomsToBackfill(ctx context.Context, owner string, now time.Time) ([]store.Room, error) {
	return t.queryRooms(ctx, `SELECT `+roomColumns+` FROM rooms
		WHERE role = 'mirror' AND owner_domain = ? AND backfill_needed = 1 AND backfill_next_at <= ? AND state <> 'archived'
		ORDER BY room_id`, owner, millis(now))
}

// --- EventRepo ---

const eventColumns = `room_id, seq, event_id, sender, txn_id, type, body, invalid`

func scanEvent(row interface{ Scan(...any) error }) (store.Event, error) {
	var (
		e       store.Event
		invalid int
	)
	if err := row.Scan(&e.RoomID, &e.Seq, &e.ID, &e.Sender, &e.TxnID, &e.Type, &e.Body, &invalid); err != nil {
		return store.Event{}, notFound(err)
	}
	e.Invalid = invalid == 1
	return e, nil
}

func (t *txn) InsertEvent(ctx context.Context, e store.Event, now time.Time) (bool, error) {
	existing, err := t.GetEvent(ctx, e.RoomID, e.Seq)
	switch {
	case err == nil:
		// 同一序号上的同一事件 ID 即为重复：不同节点对同一事件的 JSON 编码可能有字节差异，不能按正文比较。
		if existing.ID == e.ID {
			return false, nil
		}
		return false, fmt.Errorf("%w: room %s seq %d already holds event %s", store.ErrConflict, e.RoomID, e.Seq, existing.ID)
	case !errors.Is(err, store.ErrNotFound):
		return false, err
	}
	_, err = t.tx.ExecContext(ctx, `INSERT INTO room_events (`+eventColumns+`, stored_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.RoomID, e.Seq, e.ID, e.Sender, e.TxnID, e.Type, e.Body, boolInt(e.Invalid), millis(now))
	if isUniqueViolation(err) {
		return false, fmt.Errorf("%w: event %s already stored at another position", store.ErrConflict, e.ID)
	}
	return err == nil, err
}

func (t *txn) GetEvent(ctx context.Context, roomID string, seq int64) (store.Event, error) {
	return scanEvent(t.tx.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM room_events WHERE room_id = ? AND seq = ?`, roomID, seq))
}

func (t *txn) GetEventByID(ctx context.Context, eventID string) (store.Event, error) {
	return scanEvent(t.tx.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM room_events WHERE event_id = ?`, eventID))
}

func (t *txn) GetEventByTxn(ctx context.Context, roomID, sender, txnID string) (store.Event, error) {
	return scanEvent(t.tx.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM room_events
		WHERE room_id = ? AND sender = ? AND txn_id = ? AND txn_id <> ''`, roomID, sender, txnID))
}

func (t *txn) ListEvents(ctx context.Context, roomID string, afterSeq, toSeq int64, limit int) ([]store.Event, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+eventColumns+` FROM room_events
		WHERE room_id = ? AND seq > ? AND seq <= ? ORDER BY seq LIMIT ?`, roomID, afterSeq, toSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (t *txn) MaxStoredSeq(ctx context.Context, roomID string) (int64, error) {
	var v sql.NullInt64
	err := t.tx.QueryRowContext(ctx, `SELECT MAX(seq) FROM room_events WHERE room_id = ?`, roomID).Scan(&v)
	return v.Int64, err
}

// --- MemberRepo ---

const memberColumns = `room_id, user_id, user_domain, role, is_bot, active, muted, muted_until, since_seq, updated_seq`

func scanMember(row interface{ Scan(...any) error }) (store.Member, error) {
	var (
		m                    store.Member
		isBot, active, muted int
		mutedUntil           sql.NullInt64
	)
	if err := row.Scan(&m.RoomID, &m.UserID, &m.Domain, &m.Role, &isBot, &active, &muted, &mutedUntil, &m.SinceSeq, &m.UpdatedSeq); err != nil {
		return store.Member{}, notFound(err)
	}
	m.IsBot = isBot == 1
	m.Active = active == 1
	m.Muted = muted == 1
	if mutedUntil.Valid {
		v := fromMillis(mutedUntil.Int64)
		m.MutedUntil = &v
	}
	return m, nil
}

func (t *txn) UpsertMember(ctx context.Context, m store.Member) error {
	var mutedUntil any
	if m.MutedUntil != nil {
		mutedUntil = millis(*m.MutedUntil)
	}
	_, err := t.tx.ExecContext(ctx, `INSERT INTO members (`+memberColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (room_id, user_id) DO UPDATE SET user_domain = excluded.user_domain, role = excluded.role,
			is_bot = excluded.is_bot, active = excluded.active, muted = excluded.muted, muted_until = excluded.muted_until,
			since_seq = excluded.since_seq, updated_seq = excluded.updated_seq`,
		m.RoomID, m.UserID, m.Domain, m.Role, boolInt(m.IsBot), boolInt(m.Active), boolInt(m.Muted), mutedUntil, m.SinceSeq, m.UpdatedSeq)
	return err
}

func (t *txn) GetMember(ctx context.Context, roomID, userID string) (store.Member, error) {
	return scanMember(t.tx.QueryRowContext(ctx, `SELECT `+memberColumns+` FROM members WHERE room_id = ? AND user_id = ?`, roomID, userID))
}

func (t *txn) ListMembers(ctx context.Context, roomID string, activeOnly bool) ([]store.Member, error) {
	query := `SELECT ` + memberColumns + ` FROM members WHERE room_id = ?`
	if activeOnly {
		query += ` AND active = 1`
	}
	rows, err := t.tx.QueryContext(ctx, query+` ORDER BY user_id`, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (t *txn) UserSharesRoomWith(ctx context.Context, userID, domain string) (bool, error) {
	var one int
	err := t.tx.QueryRowContext(ctx, `SELECT 1 FROM members m JOIN rooms r ON r.room_id = m.room_id
		WHERE m.user_id = ?1 AND m.active = 1 AND r.state <> 'archived' AND (
			r.owner_domain = ?2
			OR EXISTS (SELECT 1 FROM room_servers rs WHERE rs.room_id = r.room_id AND rs.server = ?2 AND rs.until_seq = 0)
			OR EXISTS (SELECT 1 FROM members m2 WHERE m2.room_id = r.room_id AND m2.user_domain = ?2 AND m2.active = 1)
		) LIMIT 1`, userID, domain).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// --- DeliveryRepo ---

func (t *txn) UpsertRoomServer(ctx context.Context, rs store.RoomServer) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO room_servers
		(room_id, server, since_seq, until_seq, delivered_seq, attempts, next_attempt_at, last_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (room_id, server) DO UPDATE SET since_seq = excluded.since_seq, until_seq = excluded.until_seq,
			delivered_seq = excluded.delivered_seq, attempts = excluded.attempts,
			next_attempt_at = excluded.next_attempt_at, last_error = excluded.last_error`,
		rs.RoomID, rs.Server, rs.SinceSeq, rs.UntilSeq, rs.DeliveredSeq, rs.Attempts, millis(rs.NextAttemptAt), rs.LastError)
	return err
}

func scanRoomServer(row interface{ Scan(...any) error }, extra ...any) (store.RoomServer, error) {
	var (
		rs   store.RoomServer
		next int64
	)
	dest := append([]any{&rs.RoomID, &rs.Server, &rs.SinceSeq, &rs.UntilSeq, &rs.DeliveredSeq, &rs.Attempts, &next, &rs.LastError}, extra...)
	if err := row.Scan(dest...); err != nil {
		return store.RoomServer{}, notFound(err)
	}
	rs.NextAttemptAt = fromMillis(next)
	return rs, nil
}

const roomServerColumns = `rs.room_id, rs.server, rs.since_seq, rs.until_seq, rs.delivered_seq, rs.attempts, rs.next_attempt_at, rs.last_error`

func (t *txn) GetRoomServer(ctx context.Context, roomID, server string) (store.RoomServer, error) {
	return scanRoomServer(t.tx.QueryRowContext(ctx, `SELECT `+roomServerColumns+` FROM room_servers rs
		WHERE rs.room_id = ? AND rs.server = ?`, roomID, server))
}

func (t *txn) ListRoomServers(ctx context.Context, roomID string) ([]store.RoomServer, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+roomServerColumns+` FROM room_servers rs WHERE rs.room_id = ? ORDER BY rs.server`, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.RoomServer
	for rows.Next() {
		rs, err := scanRoomServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rs)
	}
	return out, rows.Err()
}

func (t *txn) ListDueDeliveries(ctx context.Context, server string, now time.Time) ([]store.Delivery, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+roomServerColumns+`,
			CASE WHEN rs.until_seq > 0 AND rs.until_seq < r.last_seq THEN rs.until_seq ELSE r.last_seq END AS end_seq
		FROM room_servers rs JOIN rooms r ON r.room_id = rs.room_id
		WHERE rs.server = ? AND (r.role = 'owner' OR rs.until_seq > 0) AND rs.next_attempt_at <= ?
			AND rs.delivered_seq < (CASE WHEN rs.until_seq > 0 AND rs.until_seq < r.last_seq THEN rs.until_seq ELSE r.last_seq END)
		ORDER BY rs.room_id`, server, millis(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.Delivery
	for rows.Next() {
		var d store.Delivery
		rs, err := scanRoomServer(rows, &d.EndSeq)
		if err != nil {
			return nil, err
		}
		d.RoomServer = rs
		out = append(out, d)
	}
	return out, rows.Err()
}

func (t *txn) EnqueueSubmit(ctx context.Context, item store.SubmitItem) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO submit_queue (room_id, owner, event_id, body, attempts, next_attempt_at, last_error, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, item.RoomID, item.Owner, item.EventID, item.Body, item.Attempts,
		millis(item.NextAttemptAt), item.LastError, millis(item.CreatedAt))
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: submit %s already queued", store.ErrConflict, item.EventID)
	}
	return err
}

const submitColumns = `q.id, q.room_id, q.owner, q.event_id, q.body, q.attempts, q.next_attempt_at, q.last_error, q.created_at`

func (t *txn) ListDueSubmits(ctx context.Context, owner string, now time.Time, limit int) ([]store.SubmitItem, error) {
	return t.querySubmits(ctx, `SELECT `+submitColumns+` FROM submit_queue q
		WHERE q.owner = ? AND NOT EXISTS (
			SELECT 1 FROM submit_queue h WHERE h.owner = q.owner AND h.room_id = q.room_id AND h.id <= q.id AND h.next_attempt_at > ?)
		ORDER BY q.id LIMIT ?`, owner, millis(now), limit)
}

func (t *txn) ListSubmitHeads(ctx context.Context, owner string) ([]store.SubmitItem, error) {
	return t.querySubmits(ctx, `SELECT `+submitColumns+` FROM submit_queue q
		WHERE q.id IN (SELECT MIN(id) FROM submit_queue WHERE owner = ? GROUP BY room_id) ORDER BY q.id`, owner)
}

func (t *txn) querySubmits(ctx context.Context, query string, args ...any) ([]store.SubmitItem, error) {
	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.SubmitItem
	for rows.Next() {
		var (
			it            store.SubmitItem
			next, created int64
		)
		if err := rows.Scan(&it.ID, &it.RoomID, &it.Owner, &it.EventID, &it.Body, &it.Attempts, &next, &it.LastError, &created); err != nil {
			return nil, err
		}
		it.NextAttemptAt, it.CreatedAt = fromMillis(next), fromMillis(created)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (t *txn) UpdateSubmit(ctx context.Context, item store.SubmitItem) error {
	_, err := t.tx.ExecContext(ctx, `UPDATE submit_queue SET attempts = ?, next_attempt_at = ?, last_error = ? WHERE id = ?`,
		item.Attempts, millis(item.NextAttemptAt), item.LastError, item.ID)
	return err
}

func (t *txn) DeleteSubmit(ctx context.Context, id int64) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM submit_queue WHERE id = ?`, id)
	return err
}

func (t *txn) CountSubmits(ctx context.Context) (int, error) {
	var n int
	err := t.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM submit_queue`).Scan(&n)
	return n, err
}

func (t *txn) AddDeadLetter(ctx context.Context, dl store.DeadLetter) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO dead_letters (kind, room_id, event_id, peer, code, message, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, dl.Kind, dl.RoomID, dl.EventID, dl.Peer, dl.Code, dl.Message, dl.Body, millis(dl.CreatedAt))
	return err
}

func (t *txn) ListDeadLetters(ctx context.Context, limit int) ([]store.DeadLetter, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT id, kind, room_id, event_id, peer, code, message, body, created_at
		FROM dead_letters ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.DeadLetter
	for rows.Next() {
		var (
			dl      store.DeadLetter
			created int64
		)
		if err := rows.Scan(&dl.ID, &dl.Kind, &dl.RoomID, &dl.EventID, &dl.Peer, &dl.Code, &dl.Message, &dl.Body, &created); err != nil {
			return nil, err
		}
		dl.CreatedAt = fromMillis(created)
		out = append(out, dl)
	}
	return out, rows.Err()
}

// --- MappingRepo ---

func (t *txn) SetRoomMapping(ctx context.Context, roomID, localRoomID string) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO room_map (room_id, local_room_id) VALUES (?, ?)
		ON CONFLICT (room_id) DO UPDATE SET local_room_id = excluded.local_room_id`, roomID, localRoomID)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: local room %s already mapped", store.ErrConflict, localRoomID)
	}
	return err
}

func (t *txn) GetLocalRoomID(ctx context.Context, roomID string) (string, error) {
	var v string
	err := t.tx.QueryRowContext(ctx, `SELECT local_room_id FROM room_map WHERE room_id = ?`, roomID).Scan(&v)
	return v, notFound(err)
}

func (t *txn) GetRoomIDByLocal(ctx context.Context, localRoomID string) (string, error) {
	var v string
	err := t.tx.QueryRowContext(ctx, `SELECT room_id FROM room_map WHERE local_room_id = ?`, localRoomID).Scan(&v)
	return v, notFound(err)
}

func (t *txn) GetUserMapping(ctx context.Context, federationID string) (store.UserMapping, error) {
	var (
		u                        store.UserMapping
		badgesRaw                string
		isBot, stale, anonymized int
		next, updateAt           int64
	)
	err := t.tx.QueryRowContext(ctx, `SELECT federation_id, local_user_id, display_name, avatar_url, avatar_media_id, is_bot, badges_json, anonymized, profile_stale, refresh_attempts, next_refresh_at, updated_at
		FROM user_map WHERE federation_id = ?`, federationID).
		Scan(&u.FederationID, &u.LocalUserID, &u.DisplayName, &u.AvatarURL, &u.AvatarMediaID, &isBot, &badgesRaw, &anonymized, &stale, &u.RefreshAttempts, &next, &updateAt)
	if err != nil {
		return store.UserMapping{}, notFound(err)
	}
	u.IsBot = isBot == 1
	if badgesRaw != "" {
		_ = json.Unmarshal([]byte(badgesRaw), &u.Badges)
	}
	u.Anonymized = anonymized == 1
	u.ProfileStale = stale == 1
	u.NextRefreshAt = fromMillis(next)
	u.UpdatedAt = fromMillis(updateAt)
	return u, nil
}

func (t *txn) UpsertUserMapping(ctx context.Context, u store.UserMapping) error {
	badgesRaw := ""
	if len(u.Badges) > 0 {
		if b, err := json.Marshal(u.Badges); err == nil {
			badgesRaw = string(b)
		}
	}
	_, err := t.tx.ExecContext(ctx, `INSERT INTO user_map (federation_id, local_user_id, display_name, avatar_url, avatar_media_id, is_bot, badges_json, anonymized, profile_stale, refresh_attempts, next_refresh_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (federation_id) DO UPDATE SET local_user_id = excluded.local_user_id, display_name = excluded.display_name,
			avatar_url = excluded.avatar_url, avatar_media_id = excluded.avatar_media_id, is_bot = excluded.is_bot, badges_json = excluded.badges_json, anonymized = excluded.anonymized,
			profile_stale = excluded.profile_stale, refresh_attempts = excluded.refresh_attempts,
			next_refresh_at = excluded.next_refresh_at, updated_at = excluded.updated_at`,
		u.FederationID, u.LocalUserID, u.DisplayName, u.AvatarURL, u.AvatarMediaID, boolInt(u.IsBot), badgesRaw, boolInt(u.Anonymized), boolInt(u.ProfileStale), u.RefreshAttempts, millis(u.NextRefreshAt), millis(u.UpdatedAt))
	return err
}

func (t *txn) ListUsersToRefresh(ctx context.Context, now time.Time, limit int) ([]store.UserMapping, error) {
	nowMS := millis(now)
	rows, err := t.tx.QueryContext(ctx, `SELECT federation_id FROM user_map
		WHERE anonymized = 0 AND (
			(profile_stale = 1 AND next_refresh_at <= ?)
			OR (profile_stale = 0 AND next_refresh_at > 0 AND next_refresh_at <= ?)
		)
		ORDER BY next_refresh_at LIMIT ?`, nowMS, nowMS, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := make([]store.UserMapping, 0, len(ids))
	for _, id := range ids {
		u, err := t.GetUserMapping(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

func (t *txn) MarkUsersForRefresh(ctx context.Context, federationID string, now time.Time) (int, error) {
	nowMS := millis(now)
	var (
		res sql.Result
		err error
	)
	if federationID != "" {
		res, err = t.tx.ExecContext(ctx, `UPDATE user_map SET profile_stale = 1, refresh_attempts = 0, next_refresh_at = ?
			WHERE federation_id = ? AND anonymized = 0`, nowMS, federationID)
	} else {
		res, err = t.tx.ExecContext(ctx, `UPDATE user_map SET profile_stale = 1, refresh_attempts = 0, next_refresh_at = ?
			WHERE anonymized = 0 AND local_user_id <> ''`, nowMS)
	}
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (t *txn) UpsertMessageMapping(ctx context.Context, m store.MessageMapping) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO message_map (federation_id, room_id, local_message_id, seq) VALUES (?, ?, ?, ?)
		ON CONFLICT (federation_id) DO UPDATE SET room_id = excluded.room_id, local_message_id = excluded.local_message_id, seq = excluded.seq`,
		m.FederationID, m.RoomID, m.LocalMessageID, m.Seq)
	return err
}

func (t *txn) GetMessageMapping(ctx context.Context, federationID string) (store.MessageMapping, error) {
	var m store.MessageMapping
	err := t.tx.QueryRowContext(ctx, `SELECT federation_id, room_id, local_message_id, seq FROM message_map WHERE federation_id = ?`, federationID).
		Scan(&m.FederationID, &m.RoomID, &m.LocalMessageID, &m.Seq)
	return m, notFound(err)
}

func (t *txn) ClearMappings(ctx context.Context) error {
	for _, table := range []string{"room_map", "user_map", "message_map"} {
		if _, err := t.tx.ExecContext(ctx, `DELETE FROM `+table); err != nil { //nolint:gosec // 表名来自固定列表。
			return err
		}
	}
	return nil
}

func (t *txn) CountMappings(ctx context.Context) (rooms, users, messages int, err error) {
	err = t.tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM room_map), (SELECT COUNT(*) FROM user_map), (SELECT COUNT(*) FROM message_map)`).
		Scan(&rooms, &users, &messages)
	return rooms, users, messages, err
}

// --- SecurityRepo ---

func (t *txn) ReplacePeerKeys(ctx context.Context, domain string, keys []store.PeerKey) error {
	if _, err := t.tx.ExecContext(ctx, `DELETE FROM peer_keys WHERE domain = ?`, domain); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := t.tx.ExecContext(ctx, `INSERT INTO peer_keys (domain, kid, public_key, status, not_before, expires_at, fetched_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, domain, k.KID, k.PublicKey, k.Status, millis(k.NotBefore), millis(k.ExpiresAt), millis(k.FetchedAt)); err != nil {
			return err
		}
	}
	return nil
}

func (t *txn) ListPeerKeys(ctx context.Context, domain string) ([]store.PeerKey, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT domain, kid, public_key, status, not_before, expires_at, fetched_at
		FROM peer_keys WHERE domain = ? ORDER BY kid`, domain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PeerKey
	for rows.Next() {
		var (
			k                     store.PeerKey
			nb, exp, fetchedAtVal int64
		)
		if err := rows.Scan(&k.Domain, &k.KID, &k.PublicKey, &k.Status, &nb, &exp, &fetchedAtVal); err != nil {
			return nil, err
		}
		k.NotBefore, k.ExpiresAt, k.FetchedAt = fromMillis(nb), fromMillis(exp), fromMillis(fetchedAtVal)
		out = append(out, k)
	}
	return out, rows.Err()
}
