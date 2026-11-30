// Package cache 实现本机磁盘缓存：对象数据 + 元数据分离存放，
// 索引常驻内存，容量超限时按可插拔策略（LRU/LFU）淘汰，支持 TTL 过期。
package cache

import (
	"errors"
	"os"
	"time"
)

var (
	// ErrNotFound 表示缓存未命中（不存在或已过期）。
	ErrNotFound = errors.New("cache: 未命中")
	// ErrTooLarge 表示单个对象超过缓存容量，无法缓存。
	ErrTooLarge = errors.New("cache: 对象超过缓存容量")
	// ErrClosed 表示 Store 已关闭。
	ErrClosed = errors.New("cache: 已关闭")
)

// Entry 是内存索引中的一条记录，由 Store 独占持有，外部不可直接使用。
type Entry struct {
	Key         string    `json:"key"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType,omitempty"`
	ETag        string    `json:"etag,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	LastAccess  time.Time `json:"lastAccess"`
	// ExpiresAt 为零值表示永不过期（点播对象的典型情况）。
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

func (e *Entry) expired(now time.Time) bool {
	return !e.ExpiresAt.IsZero() && now.After(e.ExpiresAt)
}

// Item 是 Entry 的只读快照，可安全地在 Store 锁外使用。
type Item struct {
	Key         string
	Path        string
	Size        int64
	ContentType string
	ETag        string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

func itemOf(e *Entry, path string) Item {
	return Item{
		Key:         e.Key,
		Path:        path,
		Size:        e.Size,
		ContentType: e.ContentType,
		ETag:        e.ETag,
		CreatedAt:   e.CreatedAt,
		ExpiresAt:   e.ExpiresAt,
	}
}

// File 是已打开的缓存对象。
//
// 之所以让 Store 在持锁时完成打开，是为了让调用方拿到的文件描述符
// 不会被并发淘汰影响（Unix 下 unlink 不影响已打开的描述符）。
type File struct {
	*os.File
	Item
}

// Stats 是缓存运行指标快照。
type Stats struct {
	Policy    string `json:"policy"`
	Items     int    `json:"items"`
	UsedBytes int64  `json:"usedBytes"`
	MaxBytes  int64  `json:"maxBytes"`
	Hits      uint64 `json:"hits"`
	Misses    uint64 `json:"misses"`
	Inserts   uint64 `json:"inserts"`
	Evictions uint64 `json:"evictions"`
	Expired   uint64 `json:"expired"`
	Rejected  uint64 `json:"rejected"`
	Errors    uint64 `json:"errors"`
}

// HitRatio 返回命中率，供监控使用。
func (s Stats) HitRatio() float64 {
	total := s.Hits + s.Misses
	if total == 0 {
		return 0
	}
	return float64(s.Hits) / float64(total)
}
