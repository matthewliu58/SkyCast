// Package originsvc 实现推流源站：接收浏览器推流、用 ffmpeg 转成多码率 HLS、
// 对外分发播放列表与分片，并内置一个网页客户端。
//
// 它是 SkyCast 里「源站」的真实实现；cmd/mockorigin 只是零依赖的联调桩。
package originsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
	"github.com/matthewliu58/SkyCast/internal/logging"
	"github.com/matthewliu58/SkyCast/internal/transcode"
	"github.com/matthewliu58/SkyCast/internal/ws"
)

// Server 是源站 HTTP 服务。
type Server struct {
	cfg   config.OriginConfig
	log   *slog.Logger
	logDB *logging.Store
	opts  transcode.Options
	http  *http.Server

	mu       sync.Mutex
	streams  map[string]*streamState
	maxBytes atomic.Int64
}

// streamState 记录一路推流的状态。
type streamState struct {
	App      string
	Name     string
	Dir      string
	Trace    string // 推流会话的链路 ID，会话内所有日志共享
	Session  *transcode.Session
	Started  time.Time
	HasAudio bool
	BytesIn  atomic.Int64
	Active   atomic.Bool
	Status   atomic.Value // string: starting / live / ended / failed
	LastErr  atomic.Value // string
}

// New 构造源站服务。
func New(cfg config.OriginConfig, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	opts := cfg.TranscodeOptions()
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.MediaDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建媒体目录失败: %w", err)
	}
	s := &Server{
		cfg:     cfg,
		log:     log,
		opts:    opts,
		streams: make(map[string]*streamState),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/api/streams", s.handleStreams)
	mux.HandleFunc("/logs", s.handleLogs)
	mux.HandleFunc("/push", s.handlePush)
	mux.Handle("/live/", s.hlsHandler())
	mux.Handle("/", s.webHandler())

	s.http = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.withTrace(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 推流是长连接，不能设置全局 ReadTimeout / WriteTimeout。
	}
	return s, nil
}

// Handler 暴露路由，便于测试。
func (s *Server) Handler() http.Handler { return s.http.Handler }

// SetLogStore 接入日志库，启用 /logs 查询接口。
func (s *Server) SetLogStore(st *logging.Store) { s.logDB = st }

// withTrace 沿用上游（edge/relay）透传的链路 ID，缺失时随机生成；
// 源站拉流日志与上游请求同 ID，推流会话另生成会话 ID（见 handlePush）。
func (s *Server) withTrace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trace := logging.SanitizeTrace(r.Header.Get(logging.HeaderRequestID))
		if trace == "" {
			trace = logging.NewID()
		}
		w.Header().Set(logging.HeaderRequestID, trace)
		next.ServeHTTP(w, r.WithContext(logging.WithTrace(r.Context(), trace)))
	})
}

// handleLogs 查询本节点入库日志：/logs?trace=<链路ID>&limit=N。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if s.logDB == nil {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "未启用日志入库（配置 log.dbPath）"})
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
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "查询日志失败: " + err.Error()})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"service": "origin", "count": len(entries), "logs": entries,
	})
}

// ListenAndServe 启动服务。
func (s *Server) ListenAndServe() error {
	s.log.Info("源站启动",
		"listen", s.cfg.Listen, "mediaDir", s.cfg.MediaDir, "webDir", s.cfg.WebDir,
		"ladder", renditionNames(s.opts.Ladder), "segment", fmt.Sprintf("%ds", s.cfg.SegmentSeconds),
		"maxStreams", s.cfg.MaxStreams,
	)
	err := s.http.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 停止接收新推流并结束所有转码进程。
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	sessions := make([]*transcode.Session, 0, len(s.streams))
	for _, st := range s.streams {
		if st.Session != nil && st.Active.Load() {
			sessions = append(sessions, st.Session)
		}
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		_ = sess.Stop()
	}
	return s.http.Shutdown(ctx)
}

// handleHealth 健康检查。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"service":  "skycast-origin",
		"streams":  s.activeCount(),
		"ladder":   renditionNames(s.opts.Ladder),
		"ffmpegOk": s.ffmpegAvailable(),
	})
}

func (s *Server) ffmpegAvailable() bool {
	path := s.cfg.FFmpeg
	if strings.ContainsRune(path, os.PathSeparator) {
		_, err := os.Stat(path)
		return err == nil
	}
	_, err := exec.LookPath(path)
	return err == nil
}

// handlePush 处理一路推流：WebSocket 接收原始码流 -> ffmpeg 多码率转码 -> HLS 落盘。
// 不带 stream 参数时由源站自动分配唯一流 ID，拉流端凭 /api/streams 里的 ID 拉流。
func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	if !ws.IsUpgrade(r) {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "推流端点需要 WebSocket 升级（ws://<host>/push?stream=app/name，省略 stream 则自动分配流ID）",
		})
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("stream"))
	if raw == "" {
		// 自动分配：默认 app 前缀 + 随机后缀，保证同机多路推流不冲突。
		raw = s.cfg.App + "/live-" + logging.NewID()[:8]
	}
	app, name, err := s.parseStream(raw)
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	key := app + "/" + name

	// 推流是长连接会话：生成随机会话 ID，会话内所有日志（接入/探测/转码/收尾）
	// 都带同一个 ID，与拉流侧的请求 ID 区分开。
	trace := logging.NewID()
	ctx := logging.WithTrace(r.Context(), trace)

	conn, err := ws.Upgrade(w, r)
	if err != nil {
		s.log.WarnContext(ctx, "推流握手失败", "stream", key, "err", err)
		return
	}
	defer conn.Close()

	if !s.acquire(key) {
		_ = conn.WriteMessage(ws.OpText, []byte("推流数已达上限"))
		s.log.WarnContext(ctx, "拒绝推流：并发达到上限", "stream", key, "max", s.cfg.MaxStreams)
		return
	}
	defer s.release(key)

	st, err := s.beginStream(app, name, trace)
	if err != nil {
		_ = conn.WriteMessage(ws.OpText, []byte(err.Error()))
		s.log.WarnContext(ctx, "推流初始化失败", "stream", key, "err", err)
		return
	}
	// 把流 ID 与会话 ID 告知推流端：拉流凭流 ID（/live/<流ID>/master.m3u8），
	// 排障凭会话 ID 反查源站日志。
	_ = conn.WriteMessage(ws.OpText, []byte("流ID: "+key))
	_ = conn.WriteMessage(ws.OpText, []byte("会话ID: "+trace))

	// 1) 先缓冲一小段数据，用 ffprobe 判断有没有音轨，再决定 ffmpeg 参数。
	sample, err := transcode.Collect(ws.NewReader(conn), s.opts.ProbeBytes, s.opts.ProbeTimeout)
	if err != nil {
		st.fail(err)
		s.log.WarnContext(ctx, "读取推流样本失败", "stream", key, "err", err)
		return
	}
	hasAudio := true
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	audio, perr := s.opts.Probe(probeCtx, sample)
	probeCancel()
	if perr != nil {
		s.log.WarnContext(ctx, "音轨探测失败，按含音频处理", "stream", key, "err", perr)
	} else {
		hasAudio = audio
	}

	// 2) 清空输出目录并拉起 ffmpeg。
	outDir := filepath.Join(s.cfg.MediaDir, app, name)
	sess, err := s.opts.StartSession(key, outDir, hasAudio)
	if err != nil {
		st.fail(err)
		_ = conn.WriteMessage(ws.OpText, []byte(err.Error()))
		s.log.ErrorContext(ctx, "启动转码失败", "stream", key, "err", err)
		return
	}
	s.attach(st, sess, hasAudio)
	defer st.finish(sess, s.log, ctx)

	if len(sample) > 0 {
		if _, err := sess.Write(sample); err != nil {
			s.log.WarnContext(ctx, "写入探测样本失败", "stream", key, "err", err)
			return
		}
		st.BytesIn.Add(int64(len(sample)))
	}

	s.log.InfoContext(ctx, "推流开始", "stream", key, "hasAudio", hasAudio,
		"variants", renditionNames(s.opts.Ladder), "dir", outDir)

	// 3) 持续把 WebSocket 二进制帧灌进 ffmpeg。
	for {
		op, data, err := conn.ReadMessage()
		if err != nil {
			if !errors.Is(err, ws.ErrClosed) {
				s.log.DebugContext(ctx, "推流连接结束", "stream", key, "err", err)
			}
			break
		}
		if op != ws.OpBinary {
			// 文本帧当作控制消息忽略，保持向前兼容。
			continue
		}
		if _, err := sess.Write(data); err != nil {
			s.log.WarnContext(ctx, "写入转码进程失败", "stream", key, "err", err)
			st.LastErr.Store(err.Error())
			break
		}
		st.BytesIn.Add(int64(len(data)))
	}
}

func (s *Server) acquire(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.streams[key]; ok && st.Active.Load() {
		// 同一路流重复推流：结束旧会话，让新推流接管。
		if st.Session != nil {
			go func() { _ = st.Session.Stop() }()
		}
		st.Active.Store(false)
		return true
	}
	if s.activeLocked() >= s.cfg.MaxStreams {
		return false
	}
	return true
}

func (s *Server) activeLocked() int {
	n := 0
	for _, st := range s.streams {
		if st.Active.Load() {
			n++
		}
	}
	return n
}

func (s *Server) release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 保留已结束的条目供 /api/streams 查询，超过一定规模后清理非活跃项。
	if len(s.streams) <= s.cfg.MaxStreams*4 {
		return
	}
	for k, st := range s.streams {
		if k != key && !st.Active.Load() {
			delete(s.streams, k)
		}
	}
}

func (s *Server) beginStream(app, name, trace string) (*streamState, error) {
	key := app + "/" + name
	st := &streamState{
		App:     app,
		Name:    name,
		Dir:     filepath.Join(s.cfg.MediaDir, app, name),
		Trace:   trace,
		Started: time.Now(),
	}
	st.Status.Store("starting")
	s.mu.Lock()
	s.streams[key] = st
	s.mu.Unlock()
	return st, nil
}

// attach 登记转码会话并置为直播中。Session/HasAudio 的读方（handleStreams、
// acquire、Shutdown）都持 s.mu，写入也必须持锁，避免竞态。
func (s *Server) attach(st *streamState, sess *transcode.Session, hasAudio bool) {
	s.mu.Lock()
	st.Session = sess
	st.HasAudio = hasAudio
	s.mu.Unlock()
	st.Active.Store(true)
	st.Status.Store("live")
}

func (st *streamState) finish(sess *transcode.Session, log *slog.Logger, ctx context.Context) {
	st.Active.Store(false)
	if err := sess.Stop(); err != nil {
		st.Status.Store("failed")
		st.LastErr.Store(err.Error())
		log.WarnContext(ctx, "转码结束异常", "stream", sess.Key(), "err", err)
		return
	}
	st.Status.Store("ended")
	bytes, elapsed, _ := sess.Stats()
	log.InfoContext(ctx, "推流结束", "stream", sess.Key(), "bytes", bytes,
		"duration", elapsed.Truncate(time.Second).String())
}

func (st *streamState) fail(err error) {
	st.Active.Store(false)
	st.Status.Store("failed")
	st.LastErr.Store(err.Error())
}

// parseStream 校验推流标识，只允许安全字符，避免路径穿越。
func (s *Server) parseStream(raw string) (app, name string, err error) {
	raw = strings.Trim(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", "", fmt.Errorf("缺少 stream 参数，形如 ?stream=%s/demo", s.cfg.App)
	}
	parts := strings.Split(raw, "/")
	switch len(parts) {
	case 1:
		app, name = s.cfg.App, parts[0]
	case 2:
		app, name = parts[0], parts[1]
	default:
		return "", "", fmt.Errorf("stream 参数只能是 name 或 app/name")
	}
	if !streamPartRe.MatchString(app) || !streamPartRe.MatchString(name) {
		return "", "", fmt.Errorf("stream 名称只允许字母、数字、下划线和短横线，且以字母或数字开头")
	}
	return app, name, nil
}

var streamPartRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func (s *Server) activeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked()
}

func (s *Server) writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func renditionNames(ladder []transcode.Rendition) []string {
	out := make([]string, 0, len(ladder))
	for _, r := range ladder {
		out = append(out, r.Name)
	}
	return out
}
