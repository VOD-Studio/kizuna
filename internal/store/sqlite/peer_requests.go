package sqlite

import (
	"context"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

const peerRequestColumns = `domain, endpoint, message, status, created_at, updated_at`

func scanPeerRequest(row interface{ Scan(dest ...any) error }) (store.PeerRequest, error) {
	var (
		r                store.PeerRequest
		created, updated int64
	)
	if err := row.Scan(&r.Domain, &r.Endpoint, &r.Message, &r.Status, &created, &updated); err != nil {
		return store.PeerRequest{}, notFound(err)
	}
	r.CreatedAt, r.UpdatedAt = fromMillis(created), fromMillis(updated)
	return r, nil
}

func (t *txn) UpsertPeerRequest(ctx context.Context, r store.PeerRequest) error {
	_, err := t.tx.ExecContext(ctx, `INSERT INTO peer_requests (`+peerRequestColumns+`) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (domain) DO UPDATE SET endpoint = excluded.endpoint, message = excluded.message, status = excluded.status, updated_at = excluded.updated_at`,
		r.Domain, r.Endpoint, r.Message, r.Status, millis(r.CreatedAt), millis(r.UpdatedAt))
	return err
}

func (t *txn) GetPeerRequest(ctx context.Context, domain string) (store.PeerRequest, error) {
	return scanPeerRequest(t.tx.QueryRowContext(ctx, `SELECT `+peerRequestColumns+` FROM peer_requests WHERE domain = ?`, domain))
}

func (t *txn) ListPeerRequests(ctx context.Context) ([]store.PeerRequest, error) {
	rows, err := t.tx.QueryContext(ctx, `SELECT `+peerRequestColumns+` FROM peer_requests ORDER BY status, created_at, domain`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.PeerRequest
	for rows.Next() {
		r, err := scanPeerRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (t *txn) CountPeerRequests(ctx context.Context, status store.PeerRequestStatus) (int, error) {
	var n int
	err := t.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM peer_requests WHERE status = ?`, status).Scan(&n)
	return n, err
}

func (t *txn) DeletePeerRequest(ctx context.Context, domain string) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM peer_requests WHERE domain = ?`, domain)
	return err
}

func (t *txn) DeleteStalePeerRequests(ctx context.Context, before time.Time) error {
	_, err := t.tx.ExecContext(ctx, `DELETE FROM peer_requests WHERE status = 'pending' AND updated_at < ?`, millis(before))
	return err
}
