package logging

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // 纯 Go 的 SQLite 驱动，无 cgo 依赖
)

// Entry 是一条入库日志。
type Entry struct {
	ID      string         `json:"id"`      // 每条日志的随机 ID
	Trace   string         `json:"trace"`   // 全链路请求 ID，可为空
	Time    time.Time      `json:"time"`    // 日志时间
	Level   string         `json:"level"`   // DEBUG / INFO / WARN / ERROR
	Service string         `json:"service"` // edge / relay / origin
	Node    string         `json:"node"`    // 节点名
	Msg     string         `json:"msg"`     // 日志消息
	Attrs   map[string]any `json:"attrs"`   // 其余结构化字段
}

// Store 是日志的 SQLite 存储：异步批量写入，避免阻塞请求路径。
type Store struct {
	db     *sql.DB
	ch     chan Entry
	done   chan struct{}
	closed atomic.Bool
	drops  atomic.Int64

	maxAge time.Duration // 入库日志保留时长，<=0 不清理

	mu     sync.Mutex
	lastGC time.Time
}

// OpenStore 打开（或创建）日志库并启动后台写入。
func OpenStore(path string, maxAgeSec int64) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	// 单连接 + WAL：写入串行化，读（/logs 查询）不被写阻塞。
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("设置 %s 失败: %w", pragma, err)
		}
	}
	schema := `
CREATE TABLE IF NOT EXISTS logs (
	id      TEXT PRIMARY KEY,
	trace   TEXT NOT NULL DEFAULT '',
	ts      INTEGER NOT NULL,
	level   TEXT NOT NULL,
	service TEXT NOT NULL DEFAULT '',
	node    TEXT NOT NULL DEFAULT '',
	msg     TEXT NOT NULL,
	attrs   TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_logs_trace ON logs(trace);
CREATE INDEX IF NOT EXISTS idx_logs_ts ON logs(ts);`
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("建表失败: %w", err)
	}
	s := &Store{
		db:     db,
		ch:     make(chan Entry, 4096),
		done:   make(chan struct{}),
		maxAge: time.Duration(maxAgeSec) * time.Second,
	}
	go s.writeLoop()
	return s, nil
}

// enqueue 非阻塞投递；队列满时丢弃并计数，日志系统绝不能拖垮业务。
func (s *Store) enqueue(e Entry) {
	if s.closed.Load() {
		return
	}
	select {
	case s.ch <- e:
	default:
		s.drops.Add(1)
	}
}

// Drops 返回因队列满被丢弃的日志条数。
func (s *Store) Drops() int64 { return s.drops.Load() }

func (s *Store) writeLoop() {
	defer close(s.done)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	batch := make([]Entry, 0, 256)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := s.insertBatch(batch); err != nil {
			fmt.Fprintf(os.Stderr, "logging: 日志入库失败: %v\n", err)
		}
		batch = batch[:0]
		s.gc()
	}
	for {
		select {
		case e, ok := <-s.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, e)
			if len(batch) >= 256 {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (s *Store) insertBatch(batch []Entry) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO logs(id, trace, ts, level, service, node, msg, attrs) VALUES(?,?,?,?,?,?,?,?)`)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer stmt.Close()
	for _, e := range batch {
		attrs, err := json.Marshal(e.Attrs)
		if err != nil {
			attrs = []byte("{}")
		}
		if _, err := stmt.Exec(e.ID, e.Trace, e.Time.UnixNano(), e.Level, e.Service, e.Node, e.Msg, string(attrs)); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// gc 定期清理超期日志，最多每 10 分钟一次。
func (s *Store) gc() {
	if s.maxAge <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.lastGC) < 10*time.Minute {
		return
	}
	s.lastGC = time.Now()
	cutoff := time.Now().Add(-s.maxAge).UnixNano()
	if _, err := s.db.Exec(`DELETE FROM logs WHERE ts < ?`, cutoff); err != nil {
		fmt.Fprintf(os.Stderr, "logging: 清理过期日志失败: %v\n", err)
	}
}

// Query 按链路 ID 查询日志（trace 为空时返回最近的日志），按时间升序。
func (s *Store) Query(trace string, limit int) ([]Entry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var rows *sql.Rows
	var err error
	if trace != "" {
		rows, err = s.db.Query(`SELECT id, trace, ts, level, service, node, msg, attrs FROM logs WHERE trace = ? ORDER BY ts DESC LIMIT ?`, trace, limit)
	} else {
		rows, err = s.db.Query(`SELECT id, trace, ts, level, service, node, msg, attrs FROM logs ORDER BY ts DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var ts int64
		var attrs string
		if err := rows.Scan(&e.ID, &e.Trace, &ts, &e.Level, &e.Service, &e.Node, &e.Msg, &attrs); err != nil {
			return nil, err
		}
		e.Time = time.Unix(0, ts)
		e.Attrs = map[string]any{}
		_ = json.Unmarshal([]byte(attrs), &e.Attrs)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 查询按新到旧取，展示反转为时间升序。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// Close 排空队列后关闭数据库。
func (s *Store) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	close(s.ch)
	<-s.done
	return s.db.Close()
}

// ---------------------------------------------------------------- slog 适配

// dbHandler 把 slog 记录转成 Entry 投递给 Store。
type dbHandler struct {
	store    *Store
	level    slog.Level
	preAttrs []slog.Attr
	groups   []string
}

func (h *dbHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *dbHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any, r.NumAttrs()+len(h.preAttrs))
	prefix := ""
	for _, g := range h.groups {
		prefix += g + "."
	}
	put := func(a slog.Attr) {
		if a.Equal(slog.Attr{}) {
			return
		}
		attrs[prefix+a.Key] = a.Value.Resolve().Any()
	}
	for _, a := range h.preAttrs {
		put(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		put(a)
		return true
	})
	// id / trace / service / node 由 metaHandler 统一补充，这里拆到独立列。
	e := Entry{
		Time:  r.Time,
		Level: r.Level.String(),
		Msg:   r.Message,
		Attrs: attrs,
	}
	if v, ok := attrs["id"].(string); ok {
		e.ID = v
		delete(attrs, "id")
	}
	if v, ok := attrs["trace"].(string); ok {
		e.Trace = v
		delete(attrs, "trace")
	}
	if v, ok := attrs["service"].(string); ok {
		e.Service = v
		delete(attrs, "service")
	}
	if v, ok := attrs["node"].(string); ok {
		e.Node = v
		delete(attrs, "node")
	}
	if e.ID == "" {
		e.ID = NewID()
	}
	h.store.enqueue(e)
	return nil
}

func (h *dbHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	nh := *h
	nh.preAttrs = append(append([]slog.Attr(nil), h.preAttrs...), attrs...)
	return &nh
}

func (h *dbHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	nh := *h
	nh.groups = append(append([]string(nil), h.groups...), name)
	return &nh
}
