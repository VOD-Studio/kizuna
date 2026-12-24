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
	MediaID       string    `json:"media_id"`
	ContentType   string    `json:"content_type"`
	ContentSHA256 string    `json:"content_sha256,omitempty"`
	Size          int64     `json:"size"`
	ModTime       time.Time `json:"mod_time"`
}

type cacheEntry struct {
	key      string
	metaHash string
	blobKey  string
	meta     cacheMeta
}

type diskCache struct {
	dir      string
	ownedDir bool
	maxBytes int64

	mu        sync.Mutex
	order     *list.List
	entries   map[string]*list.Element
	blobRefs  map[string]int
	blobSizes map[string]int64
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
		dir:       dir,
		ownedDir:  owned,
		maxBytes:  maxBytes,
		order:     list.New(),
		entries:   make(map[string]*list.Element),
		blobRefs:  make(map[string]int),
		blobSizes: make(map[string]int64),
	}
	c.loadExisting()
	return c, nil
}

func cacheHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (c *diskCache) blobPath(blobKey string) string { return filepath.Join(c.dir, blobKey+".blob") }
func (c *diskCache) metaPath(hash string) string    { return filepath.Join(c.dir, hash+".meta") }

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
		blobKey := meta.ContentSHA256
		if blobKey == "" {
			blobKey = hash
		}
		st, err := os.Stat(c.blobPath(blobKey))
		if err != nil || st.Size() != meta.Size {
			_ = os.Remove(c.metaPath(hash))
			if blobKey == hash {
				_ = os.Remove(c.blobPath(blobKey))
			}
			continue
		}
		validBlobs[blobKey+".blob"] = true
		items = append(items, loadedItem{
			entry: cacheEntry{key: meta.MediaID, metaHash: hash, blobKey: blobKey, meta: meta},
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
		if c.blobRefs[it.entry.blobKey] == 0 {
			c.blobSizes[it.entry.blobKey] = it.entry.meta.Size
			c.usedBytes += it.entry.meta.Size
		}
		c.blobRefs[it.entry.blobKey]++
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
	f, err := os.Open(c.blobPath(ent.blobKey)) //nolint:gosec // 文件名由 SHA-256 十六进制哈希生成，限定在 cacheDir 内。
	if err != nil {
		delete(c.entries, key)
		c.order.Remove(el)
		c.releaseBlobLocked(ent.blobKey, false)
		_ = os.Remove(c.metaPath(ent.metaHash))
		return nil, cacheMeta{}, false
	}
	c.order.MoveToFront(el)
	return f, ent.meta, true
}

// put 将已写完并关闭的临时文件原子提交到磁盘 LRU 缓存；按内容 SHA-256 去重共用底层 blob。
// 若单文件超过缓存上限返回 false（不删除 tmpPath）。
func (c *diskCache) put(key, contentType, contentSHA256, tmpPath string, size int64, modTime time.Time) (bool, error) {
	if size > c.maxBytes {
		return false, nil
	}
	metaHash := cacheHash(key)
	blobKey := contentSHA256
	if blobKey == "" {
		blobKey = metaHash
	}
	meta := cacheMeta{
		MediaID:       key,
		ContentType:   contentType,
		ContentSHA256: contentSHA256,
		Size:          size,
		ModTime:       modTime.UTC().Truncate(time.Second),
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

	// 若相同内容哈希的 blob 已在缓存中且磁盘文件完好，直接去重复用，避免重复占用磁盘配额（ADR-0012）。
	reused := false
	if contentSHA256 != "" && c.blobRefs[blobKey] > 0 {
		if st, err := os.Stat(c.blobPath(blobKey)); err == nil && st.Size() == size {
			reused = true
			_ = os.Remove(tmpPath)
		}
	}
	if !reused {
		if err := os.Rename(tmpPath, c.blobPath(blobKey)); err != nil {
			_ = os.Remove(metaTmpPath)
			return false, err
		}
	}
	if err := os.Rename(metaTmpPath, c.metaPath(metaHash)); err != nil {
		_ = os.Remove(metaTmpPath)
		if !reused && c.blobRefs[blobKey] == 0 {
			_ = os.Remove(c.blobPath(blobKey))
		}
		return false, err
	}

	newEnt := cacheEntry{key: key, metaHash: metaHash, blobKey: blobKey, meta: meta}
	if el, ok := c.entries[key]; ok {
		old := el.Value.(cacheEntry)
		if old.blobKey != blobKey {
			if c.blobRefs[blobKey] == 0 {
				c.blobSizes[blobKey] = size
				c.usedBytes += size
			}
			c.blobRefs[blobKey]++
			c.releaseBlobLocked(old.blobKey, true)
		}
		el.Value = newEnt
		c.order.MoveToFront(el)
	} else {
		if c.blobRefs[blobKey] == 0 {
			c.blobSizes[blobKey] = size
			c.usedBytes += size
		}
		c.blobRefs[blobKey]++
		el := c.order.PushFront(newEnt)
		c.entries[key] = el
	}
	c.evictLocked()
	return true, nil
}

func (c *diskCache) releaseBlobLocked(blobKey string, removeFile bool) {
	refs := c.blobRefs[blobKey] - 1
	if refs > 0 {
		c.blobRefs[blobKey] = refs
		return
	}
	delete(c.blobRefs, blobKey)
	if sz, ok := c.blobSizes[blobKey]; ok {
		c.usedBytes -= sz
		delete(c.blobSizes, blobKey)
	}
	if removeFile {
		_ = os.Remove(c.blobPath(blobKey))
	}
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
		_ = os.Remove(c.metaPath(ev.metaHash))
		c.releaseBlobLocked(ev.blobKey, true)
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

// mediaMetaCache 缓存入站事件登记的媒体元信息（预期 sha256、kind、文件名），
// 供内网 Bearer 鉴权请求与签名链接共用（ADR-0012）。
type mediaMetaCache struct {
	mu      sync.Mutex
	entries map[string]SignOptions
}

func newMediaMetaCache() *mediaMetaCache {
	return &mediaMetaCache{entries: make(map[string]SignOptions)}
}

func (m *mediaMetaCache) set(mediaID string, opts SignOptions) {
	if opts.SHA256 == "" && opts.Kind == "" && opts.Name == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) >= 8192 {
		clear(m.entries)
	}
	m.entries[mediaID] = opts
}

func (m *mediaMetaCache) get(mediaID string) SignOptions {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[mediaID]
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
