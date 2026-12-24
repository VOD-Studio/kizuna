package sqlite

import (
	"context"
	"database/sql/driver"

	sqlitedriver "modernc.org/sqlite"
)

// maxCachedStatements 是每个连接缓存的预编译语句上限；仓储语句是固定集合，远小于该值。
const maxCachedStatements = 512

// connector 打开带预编译语句缓存的连接。
// 驱动默认每次执行都重新解析 SQL，在小事务为主的负载下解析占去约三分之一 CPU（ADR-0017）。
type connector struct {
	dsn string
	drv sqlitedriver.Driver
}

func (c *connector) Driver() driver.Driver { return &c.drv }

func (c *connector) Connect(context.Context) (driver.Conn, error) {
	inner, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &conn{rawConn: inner.(rawConn), stmts: map[string]*cachedStmt{}}, nil
}

// rawConn 是底层驱动连接实现的接口集合。
type rawConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

// conn 为一个连接缓存预编译语句。database/sql 保证同一连接不被并发使用，因此无需加锁。
type conn struct {
	rawConn
	stmts map[string]*cachedStmt
}

type cachedStmt struct {
	stmt driver.Stmt
	// busy 表示该语句的结果集尚未关闭，此时再次执行同一语句须另行编译。
	busy bool
}

func (c *conn) cached(ctx context.Context, query string) (*cachedStmt, error) {
	if s, ok := c.stmts[query]; ok {
		if s.busy {
			return nil, nil
		}
		return s, nil
	}
	if len(c.stmts) >= maxCachedStatements {
		return nil, nil
	}
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	s := &cachedStmt{stmt: stmt}
	c.stmts[query] = s
	return s, nil
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	s, err := c.cached(ctx, query)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return c.rawConn.ExecContext(ctx, query, args)
	}
	return s.stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	s, err := c.cached(ctx, query)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return c.rawConn.QueryContext(ctx, query, args)
	}
	rows, err := s.stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	s.busy = true
	return &cachedRows{Rows: rows, stmt: s}, nil
}

func (c *conn) Close() error {
	for _, s := range c.stmts {
		_ = s.stmt.Close()
	}
	return c.rawConn.Close()
}

// cachedRows 在关闭时归还所属的缓存语句。
type cachedRows struct {
	driver.Rows
	stmt *cachedStmt
}

func (r *cachedRows) Close() error {
	r.stmt.busy = false
	return r.Rows.Close()
}
