package originsvc

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
	"github.com/matthewliu58/SkyCast/internal/transcode"
	"github.com/matthewliu58/SkyCast/internal/ws"
)

func newTestServer(t *testing.T, mutate func(*config.OriginConfig)) *Server {
	t.Helper()
	media := t.TempDir()
	web := t.TempDir()
	if err := os.WriteFile(filepath.Join(web, "index.html"), []byte("<h1>SkyCast</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.OriginConfig{
		Listen:         ":0",
		MediaDir:       media,
		WebDir:         web,
		App:            "app",
		FFmpeg:         "ffmpeg",
		FFprobe:        "ffprobe",
		SegmentSeconds: 2,
		PlaylistSize:   6,
		MaxStreams:     4,
		Ladder:         transcode.DefaultLadder(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg, log)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv
}

// writeMedia 在媒体目录里造出转码产物，模拟 ffmpeg 的输出。
func writeMedia(t *testing.T, mediaDir, rel, content string) {
	t.Helper()
	full := filepath.Join(mediaDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHLSRoutes(t *testing.T) {
	srv := newTestServer(t, nil)
	media := srv.cfg.MediaDir
	writeMedia(t, media, "app/demo/master.m3u8",
		"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\n720p/index.m3u8\n")
	writeMedia(t, media, "app/demo/720p/index.m3u8",
		"#EXTM3U\n#EXTINF:2.000,\nseg_00001.ts\n")
	writeMedia(t, media, "app/demo/720p/seg_00001.ts", "TS-DATA")

	h := srv.Handler()

	t.Run("母播放列表", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/live/app/demo/master.m3u8", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
			t.Fatalf("Content-Type = %q", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
			t.Fatalf("播放列表应禁止缓存，实际 %q", cc)
		}
		if !strings.Contains(rec.Body.String(), "720p/index.m3u8") {
			t.Fatalf("播放列表内容异常: %s", rec.Body.String())
		}
	})

	t.Run("分片支持 Range", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/live/app/demo/720p/seg_00001.ts", nil)
		req.Header.Set("Range", "bytes=0-1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("状态码 = %d, 期望 206", rec.Code)
		}
		if rec.Body.String() != "TS" {
			t.Fatalf("Range 内容 = %q", rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "video/mp2t" {
			t.Fatalf("Content-Type = %q", ct)
		}
	})

	t.Run("拒绝路径穿越", func(t *testing.T) {
		for _, target := range []string{
			"/live/../../etc/passwd",
			"/live/app/../../../etc/passwd",
			"/live/app/demo/../../../etc/passwd",
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
			if rec.Code == http.StatusOK {
				t.Fatalf("%s 不应返回 200", target)
			}
		}
	})

	t.Run("拒绝非媒体扩展名", func(t *testing.T) {
		writeMedia(t, media, "app/demo/secret.txt", "nope")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/live/app/demo/secret.txt", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("状态码 = %d, 期望 404", rec.Code)
		}
	})

	t.Run("不存在的分片返回 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/live/app/demo/720p/seg_99999.ts", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("状态码 = %d, 期望 404", rec.Code)
		}
	})
}

func TestStreamsAPI(t *testing.T) {
	srv := newTestServer(t, nil)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/streams", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var body struct {
		Streams []streamView `json:"streams"`
		Count   int          `json:"count"`
		Ladder  []string     `json:"ladder"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析 JSON 失败: %v", err)
	}
	if body.Count != 0 || len(body.Streams) != 0 {
		t.Fatalf("初始应没有推流: %+v", body)
	}
	if len(body.Ladder) != 3 {
		t.Fatalf("码率阶梯 = %v", body.Ladder)
	}

	// 手工登记一路流，验证输出字段。
	if _, err := srv.beginStream("app", "demo", "test-trace"); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/streams", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Count != 1 || body.Streams[0].Stream != "app/demo" {
		t.Fatalf("推流列表异常: %+v", body)
	}
	if body.Streams[0].ID != "app/demo" {
		t.Fatalf("流 ID 字段 = %q, 期望 app/demo", body.Streams[0].ID)
	}
	if body.Streams[0].Playlist != "/live/app/demo/master.m3u8" {
		t.Fatalf("播放列表地址 = %q", body.Streams[0].Playlist)
	}
}

func TestPushEndpointValidation(t *testing.T) {
	srv := newTestServer(t, nil)
	h := srv.Handler()

	t.Run("非升级请求", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/push?stream=app/demo", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("状态码 = %d", rec.Code)
		}
	})

	t.Run("非法流名称", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/push?stream=../evil", nil)
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "0123456789abcdef")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("状态码 = %d, 期望 400", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "stream") {
			t.Fatalf("应提示 stream 参数问题: %s", rec.Body.String())
		}
	})
}

// TestPushAutoStreamID 验证不带 stream 参数推流时，源站自动分配唯一流 ID
// 并通过 WS 告知推流端，流注册表 /api/streams 可凭 ID 发现该流。
func TestPushAutoStreamID(t *testing.T) {
	srv := newTestServer(t, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws://" + strings.TrimPrefix(ts.URL, "http://") + "/push"
	conn, err := ws.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	op, data, err := conn.ReadMessage()
	if err != nil || op != ws.OpText {
		t.Fatalf("读取流 ID 消息失败: op=%d err=%v", op, err)
	}
	id := strings.TrimPrefix(string(data), "流ID: ")
	if !strings.HasPrefix(id, "app/live-") || len(id) != len("app/live-")+8 {
		t.Fatalf("自动分配的流 ID 格式不对: %q", string(data))
	}
	if _, data, err = conn.ReadMessage(); err != nil || !strings.HasPrefix(string(data), "会话ID: ") {
		t.Fatalf("会话 ID 消息缺失: %q err=%v", string(data), err)
	}

	resp, err := http.Get(ts.URL + "/api/streams")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Streams []streamView `json:"streams"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range body.Streams {
		// 未发送媒体数据前流处于 starting，这里只验证注册表能凭 ID 发现。
		if s.ID == id && s.Trace != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("流注册表里找不到流 %q: %+v", id, body.Streams)
	}
}

func TestParseStream(t *testing.T) {
	srv := newTestServer(t, nil)
	cases := []struct {
		in        string
		app, name string
		ok        bool
	}{
		{"demo", "app", "demo", true},
		{"app/demo", "app", "demo", true},
		{"app/demo-2_x", "app", "demo-2_x", true},
		{"", "", "", false},
		{"a/b/c", "", "", false},
		{"../evil", "", "", false},
		{"app/..", "", "", false},
		{"app/.hidden", "", "", false},
	}
	for _, c := range cases {
		app, name, err := srv.parseStream(c.in)
		if c.ok && err != nil {
			t.Fatalf("%q 应通过: %v", c.in, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%q 应被拒绝", c.in)
		}
		if c.ok && (app != c.app || name != c.name) {
			t.Fatalf("%q 解析为 %s/%s", c.in, app, name)
		}
	}
}

func TestWebIndex(t *testing.T) {
	srv := newTestServer(t, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "SkyCast") {
		t.Fatalf("首页内容异常: %s", rec.Body.String())
	}
}

func TestHealthz(t *testing.T) {
	srv := newTestServer(t, func(c *config.OriginConfig) { c.FFmpeg = "/nonexistent/ffmpeg" })
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["ffmpegOk"] != false {
		t.Fatalf("不存在的 ffmpeg 应报告不可用: %+v", body)
	}
}
