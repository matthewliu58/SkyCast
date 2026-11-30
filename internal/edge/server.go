// Package edge 实现 CDN 的边缘 access 节点与 relay 中间层节点：
// 对外提供点播与直播接入，未命中时向上游拉流。
// 两种角色共用同一套缓存/回源合并实现：edge 的上游是源站或 relay，
// relay 的上游是源站，多个 edge 的回源压力在 relay 层被缓存与合并挡掉。
package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/matthewliu58/SkyCast/internal/cache"
	"github.com/matthewliu58/SkyCast/internal/config"
	"github.com/matthewliu58/SkyCast/internal/logging"
)

// Version 用于状态上报。
const Version = "1.0.0"

// Server 是边缘节点或 relay 中间层节点（由 cfg.Role 区分）。
type Server struct {
	cfg     config.EdgeConfig
	log     *slog.Logger
	logDB   *logging.Store
	origin  *OriginClient
	vod     *cache.Store
	live    *cache.Store
	stats   *Stats
	flights *flightGroup
	// prefetch 限制直播分片预取的并发度。
	prefetch chan struct{}
	started  time.Time
	httpSrv  *http.Server
}

// New 构造边缘节点，会打开两块独立的磁盘缓存（点播 / 直播分片）。
func New(cfg config.EdgeConfig, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = logging.New(cfg.LogLevel)
	}
	vodStore, err := cache.Open(cache.Options{
		Dir:        cfg.Cache.Dir,
		MaxBytes:   cfg.Cache.MaxBytes,
		Policy:     cfg.Cache.Policy,
		SweepEvery: cfg.Cache.SweepEvery.Std(),
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("打开点播缓存失败: %w", err)
	}
	liveStore, err := cache.Open(cache.Options{
		Dir:      cfg.Cache.LiveDir,
		MaxBytes: cfg.Cache.LiveMaxBytes,
		// 直播分片生命周期极短，LRU 足够，且不会因为频次统计拖慢淘汰。
		Policy:     "lru",
		SweepEvery: maxDuration(cfg.Live.SegmentTTL.Std()/2, 5*time.Second),
		Logger:     logger,
	})
	if err != nil {
		vodStore.Close()
		return nil, fmt.Errorf("打开直播缓存失败: %w", err)
	}
	slots := cfg.Live.Prefetch
	if slots < 1 {
		slots = 1
	}
	s := &Server{
		cfg:      cfg,
		log:      logger,
		origin:   NewOriginClient(cfg.OriginList(), cfg.OriginTimeout.Std(), cfg.Role),
		vod:      vodStore,
		live:     liveStore,
		stats:    &Stats{},
		flights:  newFlightGroup(),
		prefetch: make(chan struct{}, slots),
		started:  time.Now(),
	}
	s.httpSrv = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	return s, nil
}

// NodeName 返回节点名。
func (s *Server) NodeName() string { return s.cfg.Node }

// SetLogStore 接入日志库，启用 /logs 查询接口。
func (s *Server) SetLogStore(st *logging.Store) { s.logDB = st }

// roleName 返回角色的中文名称，用于日志与状态页。
func (s *Server) roleName() string {
	if s.cfg.IsRelay() {
		return "relay 中间层节点"
	}
	return "边缘节点"
}

// Handler 返回 HTTP 路由。测试可直接用它起 httptest 服务。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/status", s.handleStatus)
	mux.HandleFunc("/metrics", s.handleMetrics)
	mux.HandleFunc("/logs", s.handleLogs)
	mux.HandleFunc("/admin/purge", s.handlePurge)
	mux.HandleFunc("/vod/", s.handleVOD)
	mux.HandleFunc("/live/", s.handleLive)
	mux.HandleFunc("/", s.handleRoot)
	return s.withMiddleware(mux)
}

// ListenAndServe 启动 HTTP 服务。
func (s *Server) ListenAndServe() error {
	s.log.Info(s.roleName()+"启动",
		"node", s.cfg.Node, "role", s.cfg.Role, "listen", s.cfg.Listen, "origins", s.origin.Bases(),
		"cacheDir", s.cfg.Cache.Dir, "cacheMaxBytes", s.cfg.Cache.MaxBytes, "policy", s.cfg.Cache.Policy,
		"liveCacheDir", s.cfg.Cache.LiveDir, "liveMaxBytes", s.cfg.Cache.LiveMaxBytes,
	)
	err := s.httpSrv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 优雅退出。
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.httpSrv.Shutdown(ctx)
	s.vod.Close()
	s.live.Close()
	return err
}

// ---------------------------------------------------------------- 中间件

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		// 链路 ID：客户端自带则沿用，否则随机生成；
		// 回源时透传给上游，响应头带回，全链路日志共享同一个 ID。
		trace := logging.SanitizeTrace(r.Header.Get(logging.HeaderRequestID))
		if trace == "" {
			trace = logging.NewID()
		}
		ctx := logging.WithTrace(r.Context(), trace)
		// trace 字段由 logging 的 metaHandler 从 context 统一补充，
		// 请求路径上的日志用 s.log.XxxContext(r.Context(), ...) 即可自动携带。
		r = r.WithContext(ctx)
		rec.Header().Set(logging.HeaderRequestID, trace)
		// 播放页与边缘节点不同源（端口不同），hls.js 跨源拉流需要 CORS。
		rec.Header().Set("Access-Control-Allow-Origin", "*")
		rec.Header().Set("Access-Control-Expose-Headers", "X-Cache, X-Node, X-Upstream-Cache, X-Upstream-Node, "+logging.HeaderRequestID)
		if r.Method == http.MethodOptions {
			rec.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, OPTIONS")
			rec.Header().Set("Access-Control-Allow-Headers", "Range, Content-Type, "+logging.HeaderRequestID)
			rec.WriteHeader(http.StatusNoContent)
			return
		}
		defer func() {
			if v := recover(); v != nil {
				s.log.ErrorContext(ctx, "处理请求时 panic", "path", r.URL.Path, "panic", v)
				if rec.status == 0 {
					s.writeError(rec, http.StatusInternalServerError, "内部错误")
				}
			}
			s.stats.Requests.Add(1)
			// 访问日志用 info 级：每个请求一条，带链路 ID 落盘入库，
			// 便于用 X-Request-ID 反查 edge -> relay -> 源站全链路。
			s.log.InfoContext(ctx, "请求完成",
				"method", r.Method, "path", r.URL.Path, "status", rec.status,
				"bytes", rec.bytes, "cost", time.Since(start).Truncate(time.Millisecond).String(),
				"cache", rec.Header().Get("X-Cache"),
			)
		}()
		next.ServeHTTP(rec, r)
	})
}

// ---------------------------------------------------------------- 通用工具

// requestTarget 返回回源时使用的 URI（路径 + query）。
func requestTarget(r *http.Request) string {
	target := r.URL.EscapedPath()
	if target == "" {
		target = "/"
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	return target
}

// serveCacheFile 用 http.ServeContent 提供缓存文件，
// 自动支持 Range / If-Range / If-None-Match / HEAD。
func (s *Server) serveCacheFile(w http.ResponseWriter, r *http.Request, f *cache.File, state string) {
	contentType := f.ContentType
	if contentType == "" {
		contentType = mime.TypeByExtension(path.Ext(r.URL.Path))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	if f.ETag != "" {
		h.Set("ETag", f.ETag)
	}
	h.Set("Accept-Ranges", "bytes")
	h.Set("X-Cache", state)
	h.Set("X-Node", s.cfg.Node)
	h.Set("X-Cache-Key", f.Key)
	http.ServeContent(w, r, path.Base(r.URL.Path), f.CreatedAt, f.File)
}

var passThroughHeaders = []string{
	"Content-Type", "Content-Length", "Content-Range",
	"Accept-Ranges", "ETag", "Last-Modified", "Cache-Control", "Expires",
}

// setUpstreamHeaders 把上游的缓存状态/节点名透传到响应头，
// 便于排查 edge -> relay -> 源站链路上每一层的命中情况。
func setUpstreamHeaders(h http.Header, resp *http.Response) {
	if v := resp.Header.Get("X-Cache"); v != "" {
		h.Set("X-Upstream-Cache", v)
	}
	if v := resp.Header.Get("X-Node"); v != "" {
		h.Set("X-Upstream-Node", v)
	}
}

// proxyOrigin 直连回源，不写缓存（兜底路径：容量超限、等待超时、Range 跳跃请求等）。
func (s *Server) proxyOrigin(w http.ResponseWriter, r *http.Request, state string) {
	resp, err := s.origin.Fetch(r.Context(), requestTarget(r), r.Header.Get("Range"))
	if err != nil {
		s.stats.OriginErrors.Add(1)
		s.writeError(w, http.StatusBadGateway, "回源失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	s.passThrough(w, r, resp, state)
}

// passThrough 把源站响应（状态码 / 头 / 体）原样透传给客户端。
func (s *Server) passThrough(w http.ResponseWriter, r *http.Request, resp *http.Response, state string) {
	h := w.Header()
	for _, k := range passThroughHeaders {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	setUpstreamHeaders(h, resp)
	h.Set("X-Cache", state)
	h.Set("X-Node", s.cfg.Node)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		s.log.DebugContext(r.Context(), "源站响应传输中断", "path", r.URL.Path, "err", err)
	}
}

func (s *Server) writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Node", s.cfg.Node)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg})
}

func (s *Server) writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}

// rangeFromZero 判断 Range 是否从文件头开始（如 "bytes=0-"、"bytes=0-1023"）。
// 只有这种请求适合"先填充缓存再切片返回"，跳跃式 Range 直接回源更划算。
func rangeFromZero(h string) bool {
	h = strings.TrimSpace(h)
	if !strings.HasPrefix(strings.ToLower(h), "bytes=") {
		return false
	}
	spec := h[len("bytes="):]
	first := strings.TrimSpace(strings.Split(spec, ",")[0])
	start := strings.TrimSpace(strings.SplitN(first, "-", 2)[0])
	return start == "0"
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// ---------------------------------------------------------------- 管理接口

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.writeError(w, http.StatusNotFound, "未知路径")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, `SkyCast %s %s
点播: GET /vod/<path>   直播: GET /live/<path>
状态: /status  指标: /metrics  健康: /healthz
上游: %s
`, s.roleName(), s.cfg.Node, strings.Join(s.origin.Bases(), ", "))
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"node":        s.cfg.Node,
		"role":        s.cfg.Role,
		"version":     Version,
		"uptime":      time.Since(s.started).Truncate(time.Second).String(),
		"inflight":    s.flights.inflight(),
		"origins":     s.origin.Bases(),
		"time":        time.Now().Format(time.RFC3339),
		"cachePolicy": s.cfg.Cache.Policy,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]any{
		"node":    s.cfg.Node,
		"role":    s.cfg.Role,
		"version": Version,
		"uptime":  time.Since(s.started).Truncate(time.Second).String(),
		"edge":    s.stats.snapshot(),
		"vodCache": map[string]any{
			"stats":    s.vod.Stats(),
			"hitRatio": s.vod.Stats().HitRatio(),
			"dir":      s.cfg.Cache.Dir,
		},
		"liveCache": map[string]any{
			"stats":    s.live.Stats(),
			"hitRatio": s.live.Stats().HitRatio(),
			"dir":      s.cfg.Cache.LiveDir,
			"ttl":      s.cfg.Live.SegmentTTL.Std().String(),
		},
		"inflightFills": s.flights.inflight(),
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	prefix := "skycast_edge"
	if s.cfg.IsRelay() {
		prefix = "skycast_relay"
	}
	var b strings.Builder
	b.WriteString(s.stats.prometheus(prefix))
	writeCacheMetrics(&b, "skycast_vod_cache", s.vod.Stats())
	writeCacheMetrics(&b, "skycast_live_cache", s.live.Stats())
	_, _ = io.WriteString(w, b.String())
}

func writeCacheMetrics(b *strings.Builder, prefix string, st cache.Stats) {
	fmt.Fprintf(b, "# TYPE %s_items gauge\n%s_items %d\n", prefix, prefix, st.Items)
	fmt.Fprintf(b, "# TYPE %s_used_bytes gauge\n%s_used_bytes %d\n", prefix, prefix, st.UsedBytes)
	fmt.Fprintf(b, "# TYPE %s_max_bytes gauge\n%s_max_bytes %d\n", prefix, prefix, st.MaxBytes)
	fmt.Fprintf(b, "# TYPE %s_hits_total counter\n%s_hits_total %d\n", prefix, prefix, st.Hits)
	fmt.Fprintf(b, "# TYPE %s_misses_total counter\n%s_misses_total %d\n", prefix, prefix, st.Misses)
	fmt.Fprintf(b, "# TYPE %s_evictions_total counter\n%s_evictions_total %d\n", prefix, prefix, st.Evictions)
	fmt.Fprintf(b, "# TYPE %s_expired_total counter\n%s_expired_total %d\n", prefix, prefix, st.Expired)
}

// handleLogs 查询本节点入库日志：/logs?trace=<链路ID>&limit=N。
// 不带 trace 时返回最近的日志，便于拿响应头里的 X-Request-ID 反查全链路。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if s.logDB == nil {
		s.writeError(w, http.StatusNotFound, "未启用日志入库（配置 log.dbPath）")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	entries, err := s.logDB.Query(r.URL.Query().Get("trace"), limit)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "查询日志失败: "+err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"node": s.cfg.Node, "role": s.cfg.Role, "count": len(entries), "logs": entries,
	})
}

// handlePurge 手动清理缓存对象：POST /admin/purge?path=/vod/xxx
func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		s.writeError(w, http.StatusMethodNotAllowed, "只支持 POST/DELETE")
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		s.writeError(w, http.StatusBadRequest, "缺少 path 参数")
		return
	}
	removed := false
	switch {
	case strings.HasPrefix(p, "/vod/"):
		removed = s.vod.Remove("vod:" + p)
	case strings.HasPrefix(p, "/live/"):
		removed = s.live.Remove("live:" + p)
	default:
		s.writeError(w, http.StatusBadRequest, "path 需要以 /vod/ 或 /live/ 开头")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"path": p, "removed": removed})
}
