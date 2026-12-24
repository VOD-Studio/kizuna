package sqlite

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

// holdWriter 占住写连接，直到 release 被调用且 n 个写入已在排队，使它们合并进同一组。
func holdWriter(t *testing.T, db *DB, n int) (release func()) {
	t.Helper()
	entered, gate := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- db.Update(context.Background(), func(store.Tx) error {
			close(entered)
			<-gate
			return nil
		})
	}()
	<-entered
	return func() {
		for db.writer.waiting.Load() < int32(n) { //nolint:gosec // 测试规模很小。
			time.Sleep(time.Millisecond)
		}
		close(gate)
		must(t, <-done)
	}
}

func getKV(t *testing.T, db *DB, key string) (string, bool) {
	t.Helper()
	var (
		v  string
		ok bool
	)
	must(t, db.View(context.Background(), func(tx store.Tx) error {
		var err error
		v, ok, err = tx.GetKV(context.Background(), key)
		return err
	}))
	return v, ok
}

func TestGroupCommitIsolatesFailures(t *testing.T) {
	db, _ := openTest(t)
	const n = 20
	release := holdWriter(t, db, n)

	boom := errors.New("boom")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			ctx := context.Background()
			if i == 7 {
				ctx = canceled
			}
			errs[i] = db.Update(ctx, func(tx store.Tx) error {
				if err := tx.SetKV(ctx, fmt.Sprintf("k%d", i), "v"); err != nil {
					return err
				}
				if i%5 == 0 {
					return boom
				}
				return nil
			})
		})
	}
	release()
	wg.Wait()

	for i, err := range errs {
		_, stored := getKV(t, db, fmt.Sprintf("k%d", i))
		switch {
		case i == 7:
			if !errors.Is(err, context.Canceled) || stored {
				t.Errorf("canceled write %d: err=%v stored=%v", i, err, stored)
			}
		case i%5 == 0:
			if !errors.Is(err, boom) || stored {
				t.Errorf("failed write %d: err=%v stored=%v", i, err, stored)
			}
		case err != nil || !stored:
			t.Errorf("write %d must survive failures in its group: err=%v stored=%v", i, err, stored)
		}
	}
}

func TestGroupCommitSurvivesPanicAndMidwayCancel(t *testing.T) {
	db, _ := openTest(t)
	release := holdWriter(t, db, 3)

	var wg sync.WaitGroup
	wg.Go(func() {
		defer func() {
			if recover() == nil {
				t.Error("panic must propagate to the caller")
			}
		}()
		_ = db.Update(context.Background(), func(tx store.Tx) error {
			must(t, tx.SetKV(context.Background(), "panicked", "v"))
			panic("boom")
		})
	})
	wg.Go(func() {
		// 写入途中取消：语句不被中断，写入由 fn 的返回值决定成败，不连累同组。
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := db.Update(ctx, func(tx store.Tx) error {
			cancel()
			return tx.SetKV(ctx, "canceled-midway", "v")
		}); err != nil {
			t.Errorf("midway cancel: %v", err)
		}
	})
	wg.Go(func() {
		if err := db.Update(context.Background(), func(tx store.Tx) error {
			return tx.SetKV(context.Background(), "healthy", "v")
		}); err != nil {
			t.Errorf("healthy write: %v", err)
		}
	})
	release()
	wg.Wait()

	for key, want := range map[string]bool{"panicked": false, "canceled-midway": true, "healthy": true} {
		if _, got := getKV(t, db, key); got != want {
			t.Errorf("%s stored = %v, want %v", key, got, want)
		}
	}
}

func TestReadsDoNotWaitForWriter(t *testing.T) {
	db, _ := openTest(t)
	must(t, db.Update(context.Background(), func(tx store.Tx) error { return tx.SetKV(context.Background(), "k", "old") }))

	must(t, db.Update(context.Background(), func(tx store.Tx) error {
		if err := tx.SetKV(context.Background(), "k", "new"); err != nil {
			return err
		}
		if v, _ := getKV(t, db, "k"); v != "old" {
			t.Errorf("concurrent read = %q, want the committed value", v)
		}
		return nil
	}))
	if v, _ := getKV(t, db, "k"); v != "new" {
		t.Errorf("read after commit = %q", v)
	}
	if err := db.View(context.Background(), func(tx store.Tx) error { return tx.SetKV(context.Background(), "k", "x") }); err == nil {
		t.Error("writes inside View must fail")
	}
}

// TestStatementCacheHandlesNestedAndFailedQueries 验证语句缓存不改变执行语义：
// 结果集未关闭时可再次执行同一语句；约束冲突后缓存语句仍可复用。
func TestStatementCacheHandlesNestedAndFailedQueries(t *testing.T) {
	db, _ := openTest(t)
	ctx := context.Background()
	const insert, list = `INSERT INTO kv (key, value) VALUES (?, ?)`, `SELECT key FROM kv ORDER BY key`
	must(t, db.Update(ctx, func(tx store.Tx) error {
		q := tx.(*txn).tx
		for _, k := range []string{"a", "b", "a", "c"} {
			if _, err := q.ExecContext(ctx, insert, k, "v"); (err != nil) != (k == "a" && getCount(t, q) >= 2) {
				t.Errorf("insert %s: %v", k, err)
			}
		}
		outer, err := q.QueryContext(ctx, list)
		if err != nil {
			return err
		}
		defer outer.Close()
		seen := 0
		for outer.Next() {
			if n := getCount(t, q); n != 3 {
				t.Errorf("nested count = %d", n)
			}
			inner, err := q.QueryContext(ctx, list)
			if err != nil {
				return err
			}
			for inner.Next() {
				seen++
			}
			_ = inner.Close()
		}
		if seen != 9 {
			t.Errorf("nested rows = %d, want 9", seen)
		}
		return outer.Err()
	}))
}

func getCount(t *testing.T, q querier) int {
	t.Helper()
	var n int
	must(t, q.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM kv`).Scan(&n))
	return n
}
