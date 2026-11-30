// Package logging 提供 SkyCast 各服务统一的结构化日志：
//   - 双写 stdout 与落盘文件（按大小轮转）；
//   - 异步批量写入 SQLite，每条日志带随机 id；
//   - 通过 context 携带 trace id（HTTP 头 X-Request-ID 逐层透传），
//     同一次调用在 edge / relay / 源站上的所有日志共享该 id。
package logging

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// HeaderRequestID 是全链路请求 ID 的 HTTP 头。
// 客户端可自带；入口节点缺失时随机生成，回源时逐层透传。
const HeaderRequestID = "X-Request-ID"

// Config 是日志系统初始化参数。
type Config struct {
	Service string // 服务名：edge / relay / origin
	Node    string // 节点名
	Level   string // debug / info / warn / error
	// Dir 落盘目录，File 为空时不落盘。
	Dir  string
	File string
	// MaxBytes 单个日志文件大小上限，超出后轮转。
	MaxBytes int64
	// Backups 轮转后保留的旧文件个数。
	Backups int
	// DBPath SQLite 库文件路径，为空时不入库。
	DBPath string
	// DBMaxAge 入库日志保留时长，超期清理；<=0 表示不清理。
	DBMaxAge int64 // 秒
}

// WithDefaults 补齐默认值。
func (c Config) WithDefaults() Config {
	if c.Level == "" {
		c.Level = "info"
	}
	if c.MaxBytes <= 0 {
		c.MaxBytes = 32 << 20
	}
	if c.Backups < 0 {
		c.Backups = 0
	}
	if c.Backups == 0 {
		c.Backups = 3
	}
	return c
}

// Setup 初始化日志系统，返回日志器、日志库（可能为 nil）与关闭函数。
// 落盘或入库失败时返回错误，由调用方决定是否降级。
func Setup(c Config) (*slog.Logger, *Store, func(), error) {
	c = c.WithDefaults()
	lv := parseLevel(c.Level)

	var writers []io.Writer
	writers = append(writers, os.Stdout)
	var rot *rotatingFile
	if c.File != "" {
		dir := c.Dir
		if dir == "" {
			dir = filepath.Dir(c.File)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, nil, nil, fmt.Errorf("创建日志目录失败: %w", err)
		}
		var err error
		rot, err = openRotatingFile(filepath.Join(dir, c.File), c.MaxBytes, c.Backups)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("打开日志文件失败: %w", err)
		}
		writers = append(writers, rot)
	}

	var store *Store
	if c.DBPath != "" {
		var err error
		store, err = OpenStore(c.DBPath, c.DBMaxAge)
		if err != nil {
			if rot != nil {
				rot.Close()
			}
			return nil, nil, nil, fmt.Errorf("打开日志库失败: %w", err)
		}
	}

	text := slog.NewTextHandler(io.MultiWriter(writers...), &slog.HandlerOptions{Level: lv})
	var inner slog.Handler = text
	if store != nil {
		inner = &fanoutHandler{text: text, db: &dbHandler{store: store, level: lv}}
	}
	h := &metaHandler{inner: inner, service: c.Service, node: c.Node}
	logger := slog.New(h)

	closeFn := func() {
		if store != nil {
			store.Close()
		}
		if rot != nil {
			rot.Close()
		}
	}
	return logger, store, closeFn, nil
}

// New 保留旧接口：仅 stdout 的简单日志器，供测试与未接日志系统的场景使用。
func New(level string) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: parseLevel(level)}))
}

func parseLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// ---------------------------------------------------------------- trace 上下文

type traceKey struct{}

// WithTrace 把链路 ID 放进 context。
func WithTrace(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, traceKey{}, id)
}

// TraceFrom 取出链路 ID，没有则返回空串。
func TraceFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(traceKey{}).(string)
	return id
}

// SanitizeTrace 校验客户端自带的链路 ID：只接受长度受限的安全字符，
// 不合法时返回空串（由入口节点重新生成），避免恶意头注入日志。
func SanitizeTrace(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 64 {
		return ""
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return ""
		}
	}
	return v
}

// NewID 生成 16 位十六进制随机 ID（日志条目 id 与链路 id 共用）。
func NewID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败极罕见，退化为时间戳仍保证可用。
		return fmt.Sprintf("%016x", nowNano())
	}
	return hex.EncodeToString(b[:])
}

// ---------------------------------------------------------------- handler

// metaHandler 给每条日志补随机 id、trace、service、node 字段。
// trace 从 context 取，因此业务侧用 InfoContext 等方法即可自动携带。
type metaHandler struct {
	inner   slog.Handler
	service string
	node    string
}

func (h *metaHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *metaHandler) Handle(ctx context.Context, r slog.Record) error {
	trace := TraceFrom(ctx)
	// 先克隆再补字段，避免影响 fanout 的另一路。
	r2 := r.Clone()
	r2.AddAttrs(
		slog.String("id", NewID()),
		slog.String("trace", trace),
		slog.String("service", h.service),
		slog.String("node", h.node),
	)
	return h.inner.Handle(ctx, r2)
}

func (h *metaHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &metaHandler{inner: h.inner.WithAttrs(attrs), service: h.service, node: h.node}
}

func (h *metaHandler) WithGroup(name string) slog.Handler {
	return &metaHandler{inner: h.inner.WithGroup(name), service: h.service, node: h.node}
}

// fanoutHandler 把同一条日志同时写文本与数据库。
type fanoutHandler struct {
	text slog.Handler
	db   slog.Handler
}

func (h *fanoutHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.text.Enabled(ctx, l)
}

func (h *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	err1 := h.text.Handle(ctx, r)
	err2 := h.db.Handle(ctx, r)
	if err1 != nil {
		return err1
	}
	return err2
}

func (h *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &fanoutHandler{text: h.text.WithAttrs(attrs), db: h.db.WithAttrs(attrs)}
}

func (h *fanoutHandler) WithGroup(name string) slog.Handler {
	return &fanoutHandler{text: h.text.WithGroup(name), db: h.db.WithGroup(name)}
}
