package cache

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Meta 是写入缓存时由调用方提供的元数据。
type Meta struct {
	ContentType string
	ETag        string
	// TTL 为零表示永不过期（点播对象）；直播分片使用较短的 TTL。
	TTL time.Duration
}

// Writer 代表一次"回源 -> 落盘"的写入过程。
//
// 生命周期：NewWriter -> Write... -> Commit（成功）或 Abort（失败）。
// 在 Commit 之前数据只存在于 tmp 目录，因此不会污染缓存索引；
// 客户端中途断开时直接 Abort 即可，不会留下不完整对象。
type Writer struct {
	s        *Store
	key      string
	meta     Meta
	f        *os.File
	tmp      string
	n        int64
	tooBig   bool
	finished bool
}

// NewWriter 创建一个缓存写入器。
func (s *Store) NewWriter(key string, meta Meta) (*Writer, error) {
	if key == "" {
		return nil, errors.New("cache: key 不能为空")
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	h := s.hash(key)
	name := fmt.Sprintf("%s.%d.%d.part", h[:16], os.Getpid(), time.Now().UnixNano())
	tmp := filepath.Join(s.dir, tmpDir, name)
	if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &Writer{s: s, key: key, meta: meta, f: f, tmp: tmp}, nil
}

// Size 返回已写入字节数。
func (w *Writer) Size() int64 { return w.n }

// Write 实现 io.Writer。
//
// 超过缓存容量上限时返回 ErrTooLarge，调用方应停止写入并走直连回源兜底；
// 这样既不会写爆磁盘，也不会让上游误以为写入还在继续。
func (w *Writer) Write(p []byte) (int, error) {
	if w.finished {
		return 0, errors.New("cache: writer 已结束")
	}
	if w.tooBig {
		return 0, ErrTooLarge
	}
	if w.s.maxBytes > 0 && w.n+int64(len(p)) > w.s.maxBytes {
		w.tooBig = true
		w.discardTmp()
		w.s.bump(func(c *counters) { c.rejected++ })
		return 0, ErrTooLarge
	}
	n, err := w.f.Write(p)
	w.n += int64(n)
	if err != nil {
		return n, err
	}
	return len(p), nil
}

// Commit 把临时文件原子地落到最终位置，并登记进缓存索引。
func (w *Writer) Commit() (Item, error) {
	if w.finished {
		return Item{}, errors.New("cache: writer 已结束")
	}
	w.finished = true
	s := w.s
	if w.tooBig {
		w.discardTmp()
		return Item{}, ErrTooLarge
	}
	if w.f != nil {
		if err := w.f.Sync(); err != nil {
			s.bump(func(c *counters) { c.errors++ })
		}
		if err := w.f.Close(); err != nil {
			w.f = nil
			w.discardTmp()
			s.bump(func(c *counters) { c.errors++ })
			return Item{}, err
		}
		w.f = nil
	}
	if w.n == 0 {
		w.discardTmp()
		return Item{}, errors.New("cache: 空对象不缓存")
	}

	now := s.now()
	e := &Entry{
		Key:         w.key,
		Size:        w.n,
		ContentType: w.meta.ContentType,
		ETag:        w.meta.ETag,
		CreatedAt:   now,
		LastAccess:  now,
	}
	if w.meta.TTL > 0 {
		e.ExpiresAt = now.Add(w.meta.TTL)
	}

	dp := s.dataPath(w.key)
	mp := s.metaPath(w.key)
	if err := os.MkdirAll(filepath.Dir(dp), 0o755); err != nil {
		w.discardTmp()
		s.bump(func(c *counters) { c.errors++ })
		return Item{}, err
	}
	if err := os.Rename(w.tmp, dp); err != nil {
		w.discardTmp()
		s.bump(func(c *counters) { c.errors++ })
		return Item{}, err
	}
	w.tmp = ""
	if err := writeMeta(mp, e); err != nil {
		os.Remove(dp)
		s.bump(func(c *counters) { c.errors++ })
		return Item{}, err
	}

	s.mu.Lock()
	ok := s.insertLocked(e)
	s.mu.Unlock()
	if !ok {
		os.Remove(dp)
		os.Remove(mp)
		return Item{}, ErrTooLarge
	}
	return itemOf(e, dp), nil
}

// Abort 放弃本次写入并清理临时文件。
func (w *Writer) Abort() {
	if w.finished {
		return
	}
	w.finished = true
	w.discardTmp()
}

func (w *Writer) discardTmp() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	if w.tmp != "" {
		_ = os.Remove(w.tmp)
		w.tmp = ""
	}
}

func (s *Store) bump(f func(*counters)) {
	s.mu.Lock()
	f(&s.count)
	s.mu.Unlock()
}

// Put 把 r 的内容整体写入缓存，便于回源后一次性落盘的小对象（如直播分片）。
func (s *Store) Put(key string, r io.Reader, meta Meta) (Item, error) {
	w, err := s.NewWriter(key, meta)
	if err != nil {
		return Item{}, err
	}
	if _, err := io.Copy(w, r); err != nil {
		w.Abort()
		return Item{}, err
	}
	return w.Commit()
}
