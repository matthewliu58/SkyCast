package edge

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
	"github.com/matthewliu58/SkyCast/internal/logging"
	"github.com/matthewliu58/SkyCast/internal/originsvc"
	"github.com/matthewliu58/SkyCast/internal/transcode"
)

// chainLoggers 在测试内按服务名暂存日志器（仅测试使用，串行执行）。
var chainLoggers = map[string]*slog.Logger{}

// setupChainLog 给一个节点初始化独立的落盘 + 入库日志。
func setupChainLog(t *testing.T, service, node string) (*logging.Store, func()) {
	t.Helper()
	dir := t.TempDir()
	logger, store, closeFn, err := logging.Setup(logging.Config{
		Service: service, Node: node, Level: "debug",
		Dir: dir, File: service + ".log",
		DBPath: filepath.Join(dir, service+".db"),
	})
	if err != nil {
		t.Fatalf("logging.Setup(%s): %v", service, err)
	}
	chainLoggers[service] = logger
	return store, closeFn
}

// TestChainLogTraceID 验证 edge -> relay -> 源站三级链路上：
// 客户端自带的 X-Request-ID 逐层透传，三个节点的入库日志共享同一 ID，
// 且每条日志有自己的随机 id；/logs?trace= 可按 ID 反查。
func TestChainLogTraceID(t *testing.T) {
	// 源站：真实 originsvc，分发一个本地 HLS 分片。
	mediaDir := t.TempDir()
	segDir := filepath.Join(mediaDir, "app", "demo")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "seg-1.ts"), payload(1024), 0o644); err != nil {
		t.Fatal(err)
	}
	originStore, closeOrigin := setupChainLog(t, "origin", "origin-test")
	defer closeOrigin()
	originSrv, err := originsvc.New(config.OriginConfig{
		MediaDir: mediaDir, WebDir: mediaDir,
		Ladder: transcode.DefaultLadder(), SegmentSeconds: 2, PlaylistSize: 6, MaxStreams: 2,
	}, chainLoggers["origin"])
	if err != nil {
		t.Fatalf("originsvc.New: %v", err)
	}
	originSrv.SetLogStore(originStore)
	originTS := httptest.NewServer(originSrv.Handler())
	defer originTS.Close()

	// relay：缓存分片的中间层。
	relayStore, closeRelay := setupChainLog(t, "relay", "relay-test")
	defer closeRelay()
	relay := newChainNode(t, originTS.URL, "relay", relayStore)
	rs := httptest.NewServer(relay.Handler())
	defer rs.Close()

	// edge：直连模式，分片每次经 relay 回源。
	edgeStore, closeEdge := setupChainLog(t, "edge", "edge-test")
	defer closeEdge()
	edgeSrv := newChainNode(t, rs.URL, "edge", edgeStore)
	edgeSrv.cfg.Live.DirectFromOrigin = true
	h := edgeSrv.Handler()

	const trace = "chain-test-001"
	rec := doRequest(t, h, http.MethodGet, "/live/app/demo/seg-1.ts", map[string]string{
		logging.HeaderRequestID: trace,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("拉流状态 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(logging.HeaderRequestID); got != trace {
		t.Fatalf("响应头 X-Request-ID = %q, 期望沿用 %q", got, trace)
	}

	// 三个节点的入库日志都应出现同一个 trace，且条目 id 互不相同。
	ids := map[string]bool{}
	for _, st := range []*logging.Store{edgeStore, relayStore, originStore} {
		entries := waitTrace(t, st, trace)
		for _, e := range entries {
			if e.ID == "" || ids[e.ID] {
				t.Fatalf("日志条目 id 为空或跨节点重复: %+v", e)
			}
			ids[e.ID] = true
		}
	}

	// /logs?trace= 反查本节点日志。
	q := doRequest(t, h, http.MethodGet, "/logs?trace="+trace, nil)
	if q.Code != http.StatusOK {
		t.Fatalf("/logs 状态 = %d", q.Code)
	}
	if !strings.Contains(q.Body.String(), trace) {
		t.Fatalf("/logs 结果缺少 trace: %s", q.Body.String())
	}

	// 不带 X-Request-ID 时入口节点应随机生成并带回。
	rec2 := doRequest(t, h, http.MethodGet, "/live/app/demo/seg-1.ts", nil)
	auto := rec2.Header().Get(logging.HeaderRequestID)
	if len(auto) != 16 {
		t.Fatalf("自动生成的 X-Request-ID = %q, 期望 16 位随机 ID", auto)
	}
	waitTrace(t, edgeStore, auto)
}

// newChainNode 构造带指定日志器与日志库的 edge/relay 节点。
func newChainNode(t *testing.T, upstream, role string, store *logging.Store) *Server {
	t.Helper()
	cfg := config.EdgeConfig{
		Listen: ":0", Node: role + "-test", Role: role,
		Origin:        upstream,
		OriginTimeout: config.Duration(3 * time.Second),
		FillWait:      config.Duration(5 * time.Second),
		Cache: config.CacheConfig{
			Dir: t.TempDir(), MaxBytes: 1 << 20, Policy: "lru",
			SweepEvery: config.Duration(time.Hour),
			LiveDir:    t.TempDir(), LiveMaxBytes: 1 << 19,
		},
		Live: config.LiveConfig{
			SegmentTTL: config.Duration(time.Minute), MaxPlaylistBytes: 1 << 20,
		},
	}
	srv, err := New(cfg, chainLoggers[role])
	if err != nil {
		t.Fatalf("New(%s): %v", role, err)
	}
	srv.SetLogStore(store)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv
}

// waitTrace 轮询等待异步入库完成。
func waitTrace(t *testing.T, s *logging.Store, trace string) []logging.Entry {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := s.Query(trace, 100)
		if err != nil {
			t.Fatalf("查询日志失败: %v", err)
		}
		if len(entries) > 0 {
			return entries
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待 trace=%s 入库超时", trace)
	return nil
}
