package cache

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	dataDir = "data"
	metaDir = "meta"
	tmpDir  = "tmp"
	metaExt = ".meta"
)

// Options 是打开一个磁盘缓存所需的参数。
type Options struct {
	// Dir 缓存根目录，内部会创建 data/meta/tmp 三个子目录。
	Dir string
	// MaxBytes 容量上限，<=0 表示不限容量（不建议）。
	MaxBytes int64
	// Policy 淘汰策略：lru / lfu。
	Policy string
	// SweepEvery 过期对象清理间隔，<=0 使用 30s。
	SweepEvery time.Duration
	// Logger 日志器，可为空。
	Logger *slog.Logger
	// Now 注入时钟，仅用于测试。
	Now func() time.Time
}

// Store 是本机磁盘缓存。索引常驻内存，数据与元数据落盘。
//
// 目录结构：
//
//	<dir>/data/<hh>/<sha1>        对象数据
//	<dir>/meta/<hh>/<sha1>.meta   对象元数据
//	<dir>/tmp/<sha1>.<pid>.<ts>.part  回源写入中的临时文件
type Store struct {
	dir        string
	maxBytes   int64
	policy     Policy
	sweepEvery time.Duration
	log        *slog.Logger
	now        func() time.Time

	mu     sync.Mutex
	index  map[string]*Entry
	used   int64
	closed bool
	count  counters

	stop chan struct{}
	wg   sync.WaitGroup
}

type counters struct {
	hits      uint64
	misses    uint64
	inserts   uint64
	evictions uint64
	expired   uint64
	rejected  uint64
	errors    uint64
}

// Open 打开（或初始化）一个磁盘缓存。
func Open(opt Options) (*Store, error) {
	if strings.TrimSpace(opt.Dir) == "" {
		return nil, errors.New("cache: 必须指定缓存目录")
	}
	pol, err := NewPolicy(opt.Policy)
	if err != nil {
		return nil, err
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	nowFn := opt.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sweep := opt.SweepEvery
	if sweep <= 0 {
		sweep = 30 * time.Second
	}
	for _, d := range []string{dataDir, metaDir, tmpDir} {
		if err := os.MkdirAll(filepath.Join(opt.Dir, d), 0o755); err != nil {
			return nil, fmt.Errorf("cache: 创建目录 %s 失败: %w", d, err)
		}
	}
	s := &Store{
		dir:        opt.Dir,
		maxBytes:   opt.MaxBytes,
		policy:     pol,
		sweepEvery: sweep,
		log:        logger,
		now:        nowFn,
		index:      make(map[string]*Entry),
		stop:       make(chan struct{}),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	s.wg.Add(1)
	go s.janitor()
	logger.Debug("缓存已加载", "dir", s.dir, "policy", pol.Name(), "items", len(s.index), "usedBytes", s.used, "maxBytes", s.maxBytes)
	return s, nil
}

func (s *Store) hash(key string) string {
	sum := sha1.Sum([]byte(key))
	return hex.EncodeToString(sum[:])
}

func (s *Store) dataPath(key string) string {
	h := s.hash(key)
	return filepath.Join(s.dir, dataDir, h[:2], h)
}

func (s *Store) metaPath(key string) string {
	h := s.hash(key)
	return filepath.Join(s.dir, metaDir, h[:2], h+metaExt)
}

// Open 打开一个缓存对象。命中时返回已打开文件，调用方负责 Close。
// 若对象不存在、已过期或数据文件丢失，返回 ErrNotFound。
func (s *Store) Open(key string) (*File, error) {
	now := s.now()
	s.mu.Lock()
	e, ok := s.index[key]
	if !ok {
		s.count.misses++
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	if e.expired(now) {
		s.count.misses++
		s.count.expired++
		s.removeLocked(e, true)
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	path := s.dataPath(key)
	f, err := os.Open(path)
	if err != nil {
		// 数据文件被外部删除：清掉索引，按未命中处理。
		s.count.errors++
		s.removeLocked(e, true)
		s.mu.Unlock()
		s.log.Warn("缓存数据文件缺失，已清理索引", "key", key, "path", path, "err", err)
		return nil, ErrNotFound
	}
	e.LastAccess = now
	s.policy.OnAccess(e)
	s.count.hits++
	item := itemOf(e, path)
	s.mu.Unlock()
	return &File{File: f, Item: item}, nil
}

// Has 报告对象是否存在且未过期，不会刷新访问顺序。
func (s *Store) Has(key string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[key]
	return ok && !e.expired(now)
}

// Remove 删除一个缓存对象，返回是否确实存在。
func (s *Store) Remove(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[key]
	if !ok {
		return false
	}
	s.removeLocked(e, true)
	return true
}

// Sweep 清理所有已过期对象，返回清理数量。
func (s *Store) Sweep() int {
	now := s.now()
	s.mu.Lock()
	var victims []*Entry
	for _, e := range s.index {
		if e.expired(now) {
			victims = append(victims, e)
		}
	}
	for _, e := range victims {
		s.removeLocked(e, true)
		s.count.expired++
	}
	s.mu.Unlock()
	return len(victims)
}

// Stats 返回指标快照。
func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{
		Policy:    s.policy.Name(),
		Items:     len(s.index),
		UsedBytes: s.used,
		MaxBytes:  s.maxBytes,
		Hits:      s.count.hits,
		Misses:    s.count.misses,
		Inserts:   s.count.inserts,
		Evictions: s.count.evictions,
		Expired:   s.count.expired,
		Rejected:  s.count.rejected,
		Errors:    s.count.errors,
	}
}

// Close 停止后台清理协程。已打开的文件不受影响。
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	close(s.stop)
	s.wg.Wait()
	return nil
}

// removeLocked 从索引中移除对象并删除磁盘文件。调用方必须持有 s.mu。
//
// notifyPolicy=false 用于"策略已经把对象交出来"的场景（淘汰），
// 避免重复操作策略内部结构。
func (s *Store) removeLocked(e *Entry, notifyPolicy bool) {
	s.removeEntryLocked(e, notifyPolicy, false)
}

// removeEntryLocked 是 removeLocked 的内部实现。
//
// keepFiles=true 仅用于同 key 覆盖写：新数据已经落到同一路径上，
// 此时如果删文件会把刚写入的新数据一起删掉。
func (s *Store) removeEntryLocked(e *Entry, notifyPolicy, keepFiles bool) {
	if _, ok := s.index[e.Key]; !ok {
		return
	}
	delete(s.index, e.Key)
	s.used -= e.Size
	if s.used < 0 {
		s.used = 0
	}
	if notifyPolicy {
		s.policy.OnRemove(e)
	}
	if keepFiles {
		return
	}
	if err := os.Remove(s.dataPath(e.Key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Warn("删除缓存数据失败", "key", e.Key, "err", err)
	}
	if err := os.Remove(s.metaPath(e.Key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.log.Warn("删除缓存元数据失败", "key", e.Key, "err", err)
	}
}

// makeRoomLocked 淘汰对象直到能容纳 size 字节。返回 false 表示容量不足。
func (s *Store) makeRoomLocked(size int64) bool {
	if s.maxBytes <= 0 {
		return true
	}
	if size > s.maxBytes {
		return false
	}
	for s.used+size > s.maxBytes {
		victim := s.policy.Victim()
		if victim == nil {
			return false
		}
		s.removeLocked(victim, false)
		s.count.evictions++
	}
	return true
}

// insertLocked 把已落盘的对象登记进索引。返回 false 表示因容量不足被拒绝，
// 此时调用方需要自行删除已写入的文件。
func (s *Store) insertLocked(e *Entry) bool {
	// 同 key 覆盖：旧文件路径与新文件相同，不能删除，否则会把新数据删掉。
	if old, exists := s.index[e.Key]; exists {
		s.removeEntryLocked(old, true, true)
	}
	if !s.makeRoomLocked(e.Size) {
		s.count.rejected++
		return false
	}
	s.index[e.Key] = e
	s.used += e.Size
	s.policy.OnInsert(e)
	s.count.inserts++
	return true
}

func (s *Store) janitor() {
	defer s.wg.Done()
	t := time.NewTicker(s.sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if n := s.Sweep(); n > 0 {
				s.log.Debug("清理过期缓存对象", "count", n)
			}
		}
	}
}

// load 从磁盘恢复索引：丢弃元数据缺失/损坏、数据文件对不上、已过期的对象。
func (s *Store) load() error {
	s.cleanTmp()
	root := filepath.Join(s.dir, metaDir)
	var entries []*Entry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		// 清理上次异常退出遗留的临时元数据文件。
		if strings.HasSuffix(p, ".writing") {
			os.Remove(p)
			return nil
		}
		if !strings.HasSuffix(p, metaExt) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			s.log.Warn("读取缓存元数据失败", "path", p, "err", err)
			return nil
		}
		var e Entry
		if err := json.Unmarshal(b, &e); err != nil || e.Key == "" {
			os.Remove(p)
			return nil
		}
		dp := s.dataPath(e.Key)
		st, err := os.Stat(dp)
		if err != nil || st.Size() != e.Size {
			os.Remove(p)
			os.Remove(dp)
			return nil
		}
		if e.expired(s.now()) {
			os.Remove(p)
			os.Remove(dp)
			s.count.expired++
			return nil
		}
		if e.LastAccess.IsZero() {
			e.LastAccess = e.CreatedAt
		}
		entries = append(entries, &e)
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cache: 扫描元数据失败: %w", err)
	}
	// 按最后访问时间升序插入，保证策略内部顺序与真实热度一致。
	sort.Slice(entries, func(i, j int) bool { return entries[i].LastAccess.Before(entries[j].LastAccess) })
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		if _, ok := s.index[e.Key]; ok {
			continue
		}
		if !s.insertLocked(e) {
			os.Remove(s.dataPath(e.Key))
			os.Remove(s.metaPath(e.Key))
		}
	}
	return nil
}

func (s *Store) cleanTmp() {
	root := filepath.Join(s.dir, tmpDir)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		os.Remove(p)
		return nil
	})
}

func writeMeta(path string, e *Entry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// 临时文件名必须唯一：同一个 key 可能被并发写入，共用临时名会导致
	// 后一次 rename 找不到文件而误删刚写好的数据。
	tmp := fmt.Sprintf("%s.%d.%d.writing", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
