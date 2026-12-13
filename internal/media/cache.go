package media

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type cacheMeta struct {
	MediaID     string    `json:"media_id"`
	ContentType string    `json:"content_type"`
	Size        int64     `json:"size"`
	ModTime     time.Time `json:"mod_time"`
}

type cacheEntry struct {
	key  string
	hash string
	meta cacheMeta
}

type diskCache struct {
	dir      string
	ownedDir bool
	maxBytes int64

	mu        sync.Mutex
	order     *list.List
	entries   map[string]*list.Element
	usedBytes int64
}

func newDiskCache(dir string, maxBytes int64) (*diskCache, error) {
	owned := false
	if strings.TrimSpace(dir) == "" {
		tmp, err := os.MkdirTemp("", "kizuna-media-*")
		if err != nil {
			return nil, fmt.Errorf("create temp media cache dir: %w", err)
		}
		dir = tmp
		owned = true
	} else if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create media cache dir %q: %w", dir, err)
	}
	c := &diskCache{
		dir:      dir,
		ownedDir: owned,
		maxBytes: maxBytes,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
	}
	c.loadExisting()
	return c, nil
}

func cacheHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (c *diskCache) blobPath(hash string) string { return filepath.Join(c.dir, hash+".blob") }
func (c *diskCache) metaPath(hash string) string { return filepath.Join(c.dir, hash+".meta") }

func (c *diskCache) createTemp() (*os.File, error) {
	return os.CreateTemp(c.dir, ".tmp-*")
}

func (c *diskCache) loadExisting() {
	dirEntries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type loadedItem struct {
		entry cacheEntry
		mtime time.Time
	}
	var items []loadedItem
	validBlobs := make(map[string]bool)

	for _, de := range dirEntries {
		name := de.Name()
		if de.IsDir() {
			continue
		}
		if strings.HasPrefix(name, ".tmp-") {
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		if !strings.HasSuffix(name, ".meta") {
			continue
		}
		hash := strings.TrimSuffix(name, ".meta")
		raw, err := os.ReadFile(c.metaPath(hash)) //nolint:gosec // 路径固定在 cacheDir 内，文件名来自目录扫描。
		if err != nil {
			continue
		}
		var meta cacheMeta
		if err := json.Unmarshal(raw, &meta); err != nil || meta.MediaID == "" || meta.ContentType == "" || meta.Size < 0 {
			_ = os.Remove(c.metaPath(hash))
			_ = os.Remove(c.blobPath(hash))
			continue
		}
		if cacheHash(meta.MediaID) != hash {
			_ = os.Remove(c.metaPath(hash))
			_ = os.Remove(c.blobPath(hash))
			continue
		}
		st, err := os.Stat(c.blobPath(hash))
		if err != nil || st.Size() != meta.Size {
			_ = os.Remove(c.metaPath(hash))
			_ = os.Remove(c.blobPath(hash))
			continue
		}
		validBlobs[hash+".blob"] = true
		items = append(items, loadedItem{
			entry: cacheEntry{key: meta.MediaID, hash: hash, meta: meta},
			mtime: st.ModTime(),
		})
	}
	for _, de := range dirEntries {
		name := de.Name()
		if strings.HasSuffix(name, ".blob") && !validBlobs[name] {
			_ = os.Remove(filepath.Join(c.dir, name))
		}
	}

	// 按修改时间升序压入队头，使最新文件位于 LRU 队头、最旧文件位于队尾。
	sort.Slice(items, func(i, j int) bool { return items[i].mtime.Before(items[j].mtime) })
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range items {
		el := c.order.PushFront(it.entry)
		c.entries[it.entry.key] = el
		c.usedBytes += it.entry.meta.Size
	}
	c.evictLocked()
}

// open 原子地在锁内打开缓存文件，避免并发淘汰在查表与打开之间删除文件引发竞态。
func (c *diskCache) open(key string) (*os.File, cacheMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, cacheMeta{}, false
	}
	ent := el.Value.(cacheEntry)
	f, err := os.Open(c.blobPath(ent.hash)) //nolint:gosec // 文件名由 SHA-256 十六进制哈希生成，限定在 cacheDir 内。
	if err != nil {
		delete(c.entries, key)
		c.order.Remove(el)
		c.usedBytes -= ent.meta.Size
		_ = os.Remove(c.metaPath(ent.hash))
		return nil, cacheMeta{}, false
	}
	c.order.MoveToFront(el)
	return f, ent.meta, true
}

// put 将已写完并关闭的临时文件原子提交到磁盘 LRU 缓存；若单文件超过缓存上限返回 false（不删除 tmpPath）。
func (c *diskCache) put(key, contentType, tmpPath string, size int64, modTime time.Time) (bool, error) {
	if size > c.maxBytes {
		return false, nil
	}
	hash := cacheHash(key)
	meta := cacheMeta{
		MediaID:     key,
		ContentType: contentType,
		Size:        size,
		ModTime:     modTime.UTC().Truncate(time.Second),
	}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return false, err
	}
	metaTmp, err := os.CreateTemp(c.dir, ".tmp-meta-*")
	if err != nil {
		return false, err
	}
	metaTmpPath := metaTmp.Name()
	if _, err := metaTmp.Write(rawMeta); err != nil {
		_ = metaTmp.Close()
		_ = os.Remove(metaTmpPath)
		return false, err
	}
	if err := metaTmp.Close(); err != nil {
		_ = os.Remove(metaTmpPath)
		return false, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.Rename(tmpPath, c.blobPath(hash)); err != nil {
		_ = os.Remove(metaTmpPath)
		return false, err
	}
	if err := os.Rename(metaTmpPath, c.metaPath(hash)); err != nil {
		_ = os.Remove(metaTmpPath)
		_ = os.Remove(c.blobPath(hash))
		return false, err
	}
	if el, ok := c.entries[key]; ok {
		old := el.Value.(cacheEntry)
		c.usedBytes -= old.meta.Size
		el.Value = cacheEntry{key: key, hash: hash, meta: meta}
		c.usedBytes += size
		c.order.MoveToFront(el)
	} else {
		el := c.order.PushFront(cacheEntry{key: key, hash: hash, meta: meta})
		c.entries[key] = el
		c.usedBytes += size
	}
	c.evictLocked()
	return true, nil
}

func (c *diskCache) evictLocked() {
	for c.usedBytes > c.maxBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		ev := back.Value.(cacheEntry)
		delete(c.entries, ev.key)
		c.order.Remove(back)
		c.usedBytes -= ev.meta.Size
		_ = os.Remove(c.blobPath(ev.hash))
		_ = os.Remove(c.metaPath(ev.hash))
	}
}

func (c *diskCache) stats() (items int, usedBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.usedBytes
}

func (c *diskCache) close() error {
	if c.ownedDir {
		return os.RemoveAll(c.dir)
	}
	return nil
}

// --- 并发回源合并（标准库实现，避免引入额外第三方依赖） ---

type flightCall struct {
	done chan struct{}
	err  error
}

type flightGroup struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

func newFlightGroup() *flightGroup {
	return &flightGroup{calls: make(map[string]*flightCall)}
}

// do 合并相同 key 的并发执行；底层任务使用脱离单次请求取消的上下文，等待中的调用方仍可随自身 ctx 提前返回。
func (g *flightGroup) do(ctx context.Context, key string, fn func(context.Context) error) error {
	g.mu.Lock()
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c := &flightCall{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	bgCtx := context.WithoutCancel(ctx)
	go func() {
		defer func() {
			g.mu.Lock()
			delete(g.calls, key)
			g.mu.Unlock()
			close(c.done)
		}()
		c.err = fn(bgCtx)
	}()

	select {
	case <-c.done:
		return c.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// --- 首块嗅探元数据缓存（避免同一视频多次拖动重复探测首 512 字节） ---

type verifiedInfo struct {
	contentType string
	totalSize   int64
	expiresAt   time.Time
}

type verifiedCache struct {
	mu      sync.Mutex
	entries map[string]verifiedInfo
}

func newVerifiedCache() *verifiedCache {
	return &verifiedCache{entries: make(map[string]verifiedInfo)}
}

func (v *verifiedCache) get(key string, now time.Time) (verifiedInfo, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	info, ok := v.entries[key]
	if !ok || now.After(info.expiresAt) {
		delete(v.entries, key)
		return verifiedInfo{}, false
	}
	return info, true
}

func (v *verifiedCache) set(key string, info verifiedInfo) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.entries) >= 4096 {
		clear(v.entries)
	}
	v.entries[key] = info
}

// tempReadSeekCloser 在关闭时自动清理临时文件，用于单文件大于 maxCacheBytes 但合法（<= maxFileBytes）的流式响应。
type tempReadSeekCloser struct {
	*os.File
	path string
}

func (t *tempReadSeekCloser) Close() error {
	err := t.File.Close()
	_ = os.Remove(t.path)
	return err
}
