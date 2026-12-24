// Package sqlite 用纯 Go SQLite 驱动实现 store 仓储接口（ADR-0005）。
//
// 写入只走一个连接并按组提交合并落盘（见 writer），读取走独立的只读连接池，不排在写事务之后（ADR-0017）。
// Update 回调期间独占写连接，因此 Update 不可嵌套，也不能在事务回调里发起网络请求。
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// maxReaders 是只读连接池大小：WAL 下读事务互不阻塞，也不阻塞写入。
const maxReaders = 8

// DB 是 store.Store 的 SQLite 实现。
type DB struct {
	path   string
	db     *sql.DB
	reads  *sql.DB
	writer writer
}

var _ store.Store = (*DB)(nil)

// Open 打开（必要时创建）数据库文件并执行全部未应用的迁移。
func Open(ctx context.Context, path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create database dir: %w", err)
		}
	}
	db := openPool(path, 1, func(q url.Values) {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(FULL)")
		q.Set("_txlock", "immediate")
	})
	s := &DB{path: path, db: db, writer: writer{db: db}}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 只读连接池在迁移完成后打开；query_only 让误写在 View 中立即报错，而不是绕过写连接。
	s.reads = openPool(path, maxReaders, func(q url.Values) { q.Add("_pragma", "query_only(1)") })
	return s, nil
}

func openPool(path string, conns int, configure func(url.Values)) *sql.DB {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	configure(q)
	db := sql.OpenDB(&connector{dsn: "file:" + path + "?" + q.Encode()})
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	db.SetConnMaxLifetime(0)
	return db
}

func (s *DB) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	) STRICT`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		version, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: bad version prefix", name)
		}
		raw, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		err = s.Update(ctx, func(t store.Tx) error {
			tx := t.(*txn).tx
			var applied int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version).Scan(&applied); err != nil {
				return err
			}
			if applied > 0 {
				return nil
			}
			if _, err := tx.ExecContext(ctx, string(raw)); err != nil {
				return fmt.Errorf("apply migration %s: %w", name, err)
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, time.Now().UnixMilli())
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Update 在写事务中执行 fn，返回时该事务已落盘；并发的 Update 会合并进同一次落盘。
func (s *DB) Update(ctx context.Context, fn func(store.Tx) error) error {
	return s.writer.run(ctx, fn)
}

// View 在只读连接的一致性快照上执行 fn，能看到此前已返回的全部 Update。
func (s *DB) View(ctx context.Context, fn func(store.Tx) error) error {
	tx, err := s.reads.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(&txn{tx: tx})
}

// Snapshot 用 VACUUM INTO 生成一致性快照；目标文件已存在时失败。在独立连接上执行，不阻塞写入。
func (s *DB) Snapshot(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("snapshot %s already exists", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	// VACUUM INTO 在 query_only 连接上会被拒绝，因此按需打开一个独立连接。
	db := openPool(s.path, 1, func(url.Values) {})
	defer db.Close()
	_, err := db.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

// Close 关闭数据库。
func (s *DB) Close() error { return errors.Join(s.reads.Close(), s.db.Close()) }

// querier 是仓储方法使用的语句接口，由 *sql.Tx（读）与 groupTx（写）实现。
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type txn struct {
	tx querier
}

var _ store.Tx = (*txn)(nil)

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMillis(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	return err
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// Savepoint 实现 store.Tx：保存点可嵌套，同名时作用于最近的一个。
func (t *txn) Savepoint(ctx context.Context, fn func() error) error {
	if _, err := t.tx.ExecContext(ctx, "SAVEPOINT nested"); err != nil {
		return err
	}
	if err := fn(); err != nil {
		if _, rerr := t.tx.ExecContext(ctx, "ROLLBACK TO nested"); rerr != nil {
			return errors.Join(err, rerr)
		}
		_, rerr := t.tx.ExecContext(ctx, "RELEASE nested")
		return errors.Join(err, rerr)
	}
	_, err := t.tx.ExecContext(ctx, "RELEASE nested")
	return err
}
