package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/VOD-Studio/kizuna/internal/store"
)

// maxGroup 是一次落盘最多合并的写入数，避免持续排队时先完成的写入迟迟得不到确认。
const maxGroup = 64

// writer 串行执行写入并做组提交：落盘（fsync）期间到达的写入排队等待，随后合并进同一个事务一次落盘。
// 没有并发时每个写入独立提交，不引入等待窗口。
//
// 每个写入在调用方自己的 goroutine 里执行，用 SAVEPOINT 隔离：单个写入失败只回滚自己，
// 不影响同组其他写入。所有写入都在整组落盘后才返回，因此返回成功即已持久化。
type writer struct {
	db *sql.DB
	// waiting 是正在排队的写入数；大于零时当前写入把事务交给下一个，由最后一个负责提交。
	waiting atomic.Int32
	mu      sync.Mutex // 保护 group 与写连接的使用权。
	group   *group
}

// group 是一组共享同一事务的写入。
type group struct {
	tx   *sql.Tx
	size int
	done chan struct{} // 提交或回滚后关闭，此后 err 只读。
	err  error
}

func (w *writer) run(ctx context.Context, fn func(store.Tx) error) error {
	w.waiting.Add(1)
	w.mu.Lock()
	w.waiting.Add(-1)

	g := w.group
	if g == nil {
		if err := ctx.Err(); err != nil {
			w.mu.Unlock()
			return err
		}
		// 事务由整组共享，不能随某一个调用方的上下文取消而回滚。
		tx, err := w.db.BeginTx(context.WithoutCancel(ctx), nil)
		if err != nil {
			w.mu.Unlock()
			return fmt.Errorf("begin: %w", err)
		}
		g = &group{tx: tx, done: make(chan struct{})}
		w.group = g
	}
	g.size++

	var err error
	finished := false
	// fn 可能 panic：无论如何都要结束本次写入并移交或提交事务，否则同组写入会永远等待。
	defer func() {
		if !finished {
			w.finish(g, g.rollbackMember(ctx))
		}
	}()
	if err = ctx.Err(); err == nil {
		err = g.exec(ctx, fn)
	}
	finished = true

	w.finish(g, nil)
	<-g.done
	if g.err != nil {
		return g.err
	}
	return err
}

const savepoint = "member"

// exec 在 SAVEPOINT 中执行一个写入；返回 fn 自身的错误。事务本身损坏时记录到 g.err，整组失败。
func (g *group) exec(ctx context.Context, fn func(store.Tx) error) error {
	if g.err != nil {
		return g.err
	}
	stmt := context.WithoutCancel(ctx)
	if _, err := g.tx.ExecContext(stmt, "SAVEPOINT "+savepoint); err != nil {
		g.err = fmt.Errorf("begin: %w", err)
		return g.err
	}
	if err := fn(&txn{tx: groupTx{g.tx}}); err != nil {
		if rerr := g.rollbackMember(ctx); rerr != nil {
			g.err = rerr
		}
		return err
	}
	if _, err := g.tx.ExecContext(stmt, "RELEASE "+savepoint); err != nil {
		g.err = fmt.Errorf("commit: %w", err)
	}
	return g.err
}

// rollbackMember 撤销当前写入，保留同组此前的写入。
func (g *group) rollbackMember(ctx context.Context) error {
	if _, err := g.tx.ExecContext(context.WithoutCancel(ctx), "ROLLBACK TO "+savepoint+"; RELEASE "+savepoint); err != nil {
		// 磁盘写满、IO 错误等会让 SQLite 自动回滚整个事务，此时保存点已不存在，同组写入一并失败。
		return fmt.Errorf("rollback: %w", err)
	}
	return nil
}

// finish 结束当前写入：仍有写入排队且未达上限时移交事务，否则提交整组。调用时持有 w.mu，返回时已释放。
func (w *writer) finish(g *group, fatal error) {
	if fatal != nil {
		g.err = fatal
	}
	if g.err == nil && g.size < maxGroup && w.waiting.Load() > 0 {
		w.mu.Unlock() // 排队者已计入 waiting，必定会接手并负责提交。
		return
	}
	if g.err != nil {
		_ = g.tx.Rollback()
	} else if err := g.tx.Commit(); err != nil {
		g.err = fmt.Errorf("commit: %w", err)
		_ = g.tx.Rollback()
	}
	w.group = nil
	close(g.done)
	w.mu.Unlock()
}

// groupTx 让组内语句不受单个调用方取消影响：SQLite 中断写语句会回滚整个事务，连累同组其他写入。
type groupTx struct{ tx *sql.Tx }

func (g groupTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return g.tx.ExecContext(context.WithoutCancel(ctx), query, args...)
}

func (g groupTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return g.tx.QueryContext(context.WithoutCancel(ctx), query, args...)
}

func (g groupTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return g.tx.QueryRowContext(context.WithoutCancel(ctx), query, args...)
}
