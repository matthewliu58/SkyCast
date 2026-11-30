package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
)

// testOrigin 是可观察、可注入延迟/故障的假源站。
type testOrigin struct {
	mu     sync.Mutex
	counts map[string]int
	files  map[string][]byte
	live   map[string]string
	status map[string]int
	delay  time.Duration
}

func newTestOrigin() *testOrigin {
	return &testOrigin{
		counts: make(map[string]int),
		files:  make(map[string][]byte),
		live:   make(map[string]string),
		status: make(map[string]int),
	}
}

func (o *testOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.counts[r.URL.Path]++
	body, isFile := o.files[r.URL.Path]
	live, isLive := o.live[r.URL.Path]
	st := o.status[r.URL.Path]
	delay := o.delay
	o.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	switch {
	case st != 0:
		http.Error(w, "origin error", st)
	case isFile:
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "movie.mp4", time.Unix(1700000000, 0), bytes.NewReader(body))
	case isLive:
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, live)
	default:
		http.NotFound(w, r)
	}
}

func (o *testOrigin) count(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.counts[path]
}

func (o *testOrigin) setDelay(d time.Duration) {
	o.mu.Lock()
	o.delay = d
	o.mu.Unlock()
}

func newTestEdge(t *testing.T, originURL string, mutate func(*config.EdgeConfig)) *Server {
	t.Helper()
	cfg := config.EdgeConfig{
		Listen:        ":0",
		Node:          "edge-test",
		Origin:        originURL,
		OriginTimeout: config.Duration(3 * time.Second),
		FillWait:      config.Duration(5 * time.Second),
		Cache: config.CacheConfig{
			Dir:          t.TempDir(),
			MaxBytes:     1 << 20,
			Policy:       "lru",
			SweepEvery:   config.Duration(time.Hour),
			LiveDir:      t.TempDir(),
			LiveMaxBytes: 1 << 19,
		},
		Live: config.LiveConfig{
			SegmentTTL:       config.Duration(time.Minute),
			Prefetch:         0,
			MaxPlaylistBytes: 1 << 20,
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return srv
}

func doRequest(t *testing.T, h http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func payload(n int) []byte {
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte(i * 31 % 251)
	}
	return buf
}

func TestVODMissThenHit(t *testing.T) {
	origin := newTestOrigin()
	data := payload(4096)
	origin.files["/vod/movie.mp4"] = data
	ts := httptest.NewServer(origin)
	defer ts.Close()

	srv := newTestEdge(t, ts.URL, nil)
	h := srv.Handler()

	first := doRequest(t, h, http.MethodGet, "/vod/movie.mp4", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("首次请求状态 = %d", first.Code)
	}
	if got := first.Header().Get("X-Cache"); got != "MISS" {
		t.Fatalf("首次请求 X-Cache = %q, 期望 MISS", got)
	}
	if !bytes.Equal(first.Body.Bytes(), data) {
		t.Fatal("首次请求响应体与源站不一致")
	}

	second := doRequest(t, h, http.MethodGet, "/vod/movie.mp4", nil)
	if got := second.Header().Get("X-Cache"); got != "HIT" {
		t.Fatalf("二次请求 X-Cache = %q, 期望 HIT", got)
	}
	if !bytes.Equal(second.Body.Bytes(), data) {
		t.Fatal("命中缓存后响应体不一致")
	}
	if n := origin.count("/vod/movie.mp4"); n != 1 {
		t.Fatalf("源站被访问 %d 次, 期望 1 次", n)
	}
	if st := srv.vod.Stats(); st.Items != 1 || st.Hits != 1 {
		t.Fatalf("点播缓存指标异常: %+v", st)
	}
}

func TestVODRangeOnHitAndMiss(t *testing.T) {
	data := payload(2048)

	t.Run("命中后按范围返回", func(t *testing.T) {
		origin := newTestOrigin()
		origin.files["/vod/movie.mp4"] = data
		ts := httptest.NewServer(origin)
		defer ts.Close()
		// 预热缓存。
		origin.setDelay(50 * time.Millisecond)
		srv := newTestEdge(t, ts.URL, nil)
		h := srv.Handler()
		if rec := doRequest(t, h, http.MethodGet, "/vod/movie.mp4", nil); rec.Code != 200 {
			t.Fatalf("预热失败: %d", rec.Code)
		}

		rec := doRequest(t, h, http.MethodGet, "/vod/movie.mp4", map[string]string{"Range": "bytes=100-199"})
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("状态 = %d, 期望 206", rec.Code)
		}
		if got, want := rec.Body.Bytes(), data[100:200]; !bytes.Equal(got, want) {
			t.Fatal("Range 响应体不正确")
		}
		wantRange := "bytes 100-199/2048"
		if got := rec.Header().Get("Content-Range"); got != wantRange {
			t.Fatalf("Content-Range = %q, 期望 %q", got, wantRange)
		}
		if n := origin.count("/vod/movie.mp4"); n != 1 {
			t.Fatalf("源站访问 %d 次, 期望 1 次", n)
		}
	})

	t.Run("未命中带范围请求会先填充再切片", func(t *testing.T) {
		origin := newTestOrigin()
		origin.files["/vod/movie.mp4"] = data
		ts := httptest.NewServer(origin)
		defer ts.Close()
		srv := newTestEdge(t, ts.URL, nil)

		rec := doRequest(t, srv.Handler(), http.MethodGet, "/vod/movie.mp4",
			map[string]string{"Range": "bytes=0-99"})
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("状态 = %d, 期望 206", rec.Code)
		}
		if got, want := rec.Body.Bytes(), data[:100]; !bytes.Equal(got, want) {
			t.Fatal("Range 响应体不正确")
		}
		// 再次请求其他范围应直接命中缓存。
		rec2 := doRequest(t, srv.Handler(), http.MethodGet, "/vod/movie.mp4",
			map[string]string{"Range": "bytes=1000-1099"})
		if rec2.Code != http.StatusPartialContent {
			t.Fatalf("状态 = %d, 期望 206", rec2.Code)
		}
		if got, want := rec2.Body.Bytes(), data[1000:1100]; !bytes.Equal(got, want) {
			t.Fatal("第二次 Range 响应体不正确")
		}
		if n := origin.count("/vod/movie.mp4"); n != 1 {
			t.Fatalf("源站访问 %d 次, 期望 1 次", n)
		}
	})
}

func TestVODConcurrentRequestsShareOneOriginFetch(t *testing.T) {
	origin := newTestOrigin()
	data := payload(8192)
	origin.files["/vod/hot.mp4"] = data
	origin.setDelay(80 * time.Millisecond)
	ts := httptest.NewServer(origin)
	defer ts.Close()

	srv := newTestEdge(t, ts.URL, nil)
	h := srv.Handler()

	const workers = 8
	var wg sync.WaitGroup
	results := make([][]byte, workers)
	codes := make([]int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := doRequest(t, h, http.MethodGet, "/vod/hot.mp4", nil)
			results[idx] = append([]byte(nil), rec.Body.Bytes()...)
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		if codes[i] != http.StatusOK {
			t.Fatalf("第 %d 个请求状态 = %d", i, codes[i])
		}
		if !bytes.Equal(results[i], data) {
			t.Fatalf("第 %d 个请求响应体不完整, 长度 %d", i, len(results[i]))
		}
	}
	if n := origin.count("/vod/hot.mp4"); n != 1 {
		t.Fatalf("源站被访问 %d 次, 期望只有 1 次（同 key 回源合并失效）", n)
	}
}

func TestVODOriginErrorNotCached(t *testing.T) {
	origin := newTestOrigin()
	origin.status["/vod/broken.mp4"] = http.StatusNotFound
	ts := httptest.NewServer(origin)
	defer ts.Close()

	srv := newTestEdge(t, ts.URL, nil)
	h := srv.Handler()

	first := doRequest(t, h, http.MethodGet, "/vod/broken.mp4", nil)
	if first.Code != http.StatusNotFound {
		t.Fatalf("状态 = %d, 期望 404", first.Code)
	}
	second := doRequest(t, h, http.MethodGet, "/vod/broken.mp4", nil)
	if second.Code != http.StatusNotFound {
		t.Fatalf("状态 = %d, 期望 404", second.Code)
	}
	if n := origin.count("/vod/broken.mp4"); n != 2 {
		t.Fatalf("源站访问 %d 次, 期望 2 次（错误响应不应被缓存）", n)
	}
}

func TestVODOversizeIsServedButNotCached(t *testing.T) {
	origin := newTestOrigin()
	data := payload(4096)
	origin.files["/vod/big.mp4"] = data
	ts := httptest.NewServer(origin)
	defer ts.Close()

	// 缓存容量小于对象体积：本次仍要正常返回，只是不回填。
	srv := newTestEdge(t, ts.URL, func(cfg *config.EdgeConfig) { cfg.Cache.MaxBytes = 1024 })
	h := srv.Handler()

	first := doRequest(t, h, http.MethodGet, "/vod/big.mp4", nil)
	if first.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), data) {
		t.Fatalf("超大对象应正常返回, code=%d len=%d", first.Code, first.Body.Len())
	}
	second := doRequest(t, h, http.MethodGet, "/vod/big.mp4", nil)
	if got := second.Header().Get("X-Cache"); got != "MISS" {
		t.Fatalf("超大对象不应进入缓存, X-Cache=%q", got)
	}
	if n := origin.count("/vod/big.mp4"); n != 2 {
		t.Fatalf("源站访问 %d 次, 期望 2 次", n)
	}
}

func TestLivePlaylistRewrite(t *testing.T) {
	origin := newTestOrigin()
	ts := httptest.NewServer(origin)
	defer ts.Close()

	origin.live["/live/app/stream/index.m3u8"] = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\n" +
		ts.URL + "/live/app/stream/chunklist.m3u8\n"
	origin.live["/live/app/stream/chunklist.m3u8"] = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.000,\nseg-1.ts\n"

	srv := newTestEdge(t, ts.URL, nil)
	h := srv.Handler()

	master := doRequest(t, h, http.MethodGet, "/live/app/stream/index.m3u8", nil)
	if master.Code != http.StatusOK {
		t.Fatalf("母列表状态 = %d", master.Code)
	}
	body := master.Body.String()
	if !bytes.Contains([]byte(body), []byte("/live/app/stream/chunklist.m3u8")) {
		t.Fatalf("母列表未改写到边缘路径: %s", body)
	}
	if bytes.Contains([]byte(body), []byte(ts.URL)) {
		t.Fatalf("母列表仍包含源站绝对地址: %s", body)
	}

	media := doRequest(t, h, http.MethodGet, "/live/app/stream/chunklist.m3u8", nil)
	if media.Code != http.StatusOK {
		t.Fatalf("媒体列表状态 = %d", media.Code)
	}
	if got := media.Body.String(); got != origin.live["/live/app/stream/chunklist.m3u8"] {
		t.Fatalf("相对地址的媒体列表应原样返回, 实际: %q", got)
	}
	if got := media.Header().Get("Cache-Control"); got == "" {
		t.Fatal("播放列表应带有 no-cache 头")
	}
}

func TestLiveSegmentCacheAndTTL(t *testing.T) {
	origin := newTestOrigin()
	seg := payload(1024)
	origin.files["/live/app/stream/seg-1.ts"] = seg
	ts := httptest.NewServer(origin)
	defer ts.Close()

	srv := newTestEdge(t, ts.URL, func(cfg *config.EdgeConfig) {
		cfg.Live.SegmentTTL = config.Duration(80 * time.Millisecond)
	})
	h := srv.Handler()

	first := doRequest(t, h, http.MethodGet, "/live/app/stream/seg-1.ts", nil)
	if first.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), seg) {
		t.Fatalf("首个分片请求失败: code=%d len=%d", first.Code, first.Body.Len())
	}
	if got := first.Header().Get("X-Cache"); got != "MISS-TO-ORIGIN" {
		t.Fatalf("首个分片 X-Cache = %q", got)
	}

	second := doRequest(t, h, http.MethodGet, "/live/app/stream/seg-1.ts", nil)
	if got := second.Header().Get("X-Cache"); got != "HIT" {
		t.Fatalf("二次分片 X-Cache = %q, 期望 HIT", got)
	}
	if n := origin.count("/live/app/stream/seg-1.ts"); n != 1 {
		t.Fatalf("源站访问 %d 次, 期望 1 次", n)
	}

	time.Sleep(120 * time.Millisecond)
	third := doRequest(t, h, http.MethodGet, "/live/app/stream/seg-1.ts", nil)
	if got := third.Header().Get("X-Cache"); got != "MISS-TO-ORIGIN" {
		t.Fatalf("TTL 过期后 X-Cache = %q, 期望 MISS-TO-ORIGIN", got)
	}
	if n := origin.count("/live/app/stream/seg-1.ts"); n != 2 {
		t.Fatalf("源站访问 %d 次, 期望 2 次", n)
	}
}

func TestLiveSegmentDirectFromOrigin(t *testing.T) {
	origin := newTestOrigin()
	seg := payload(1024)
	origin.files["/live/app/stream/seg-1.ts"] = seg
	ts := httptest.NewServer(origin)
	defer ts.Close()

	srv := newTestEdge(t, ts.URL, func(cfg *config.EdgeConfig) {
		cfg.Live.DirectFromOrigin = true
	})
	h := srv.Handler()

	for i := 1; i <= 2; i++ {
		res := doRequest(t, h, http.MethodGet, "/live/app/stream/seg-1.ts", nil)
		if res.Code != http.StatusOK || !bytes.Equal(res.Body.Bytes(), seg) {
			t.Fatalf("第 %d 次分片请求失败: code=%d len=%d", i, res.Code, res.Body.Len())
		}
		if got := res.Header().Get("X-Cache"); got != "MISS-DIRECT" {
			t.Fatalf("第 %d 次 X-Cache = %q, 期望 MISS-DIRECT", i, got)
		}
	}
	// 直连模式不落盘：每次请求都要回源。
	if n := origin.count("/live/app/stream/seg-1.ts"); n != 2 {
		t.Fatalf("源站访问 %d 次, 期望 2 次", n)
	}
	if srv.live.Has(liveKey("/live/app/stream/seg-1.ts")) {
		t.Fatal("直连模式下不应写入直播分片缓存")
	}
}

func TestPurgeRemovesCache(t *testing.T) {
	origin := newTestOrigin()
	origin.files["/vod/movie.mp4"] = payload(1024)
	ts := httptest.NewServer(origin)
	defer ts.Close()

	srv := newTestEdge(t, ts.URL, nil)
	h := srv.Handler()

	doRequest(t, h, http.MethodGet, "/vod/movie.mp4", nil)
	if rec := doRequest(t, h, http.MethodGet, "/vod/movie.mp4", nil); rec.Header().Get("X-Cache") != "HIT" {
		t.Fatal("预热后应命中")
	}

	purge := doRequest(t, h, http.MethodPost, "/admin/purge?path=/vod/movie.mp4", nil)
	if purge.Code != http.StatusOK {
		t.Fatalf("purge 状态 = %d", purge.Code)
	}
	var purgeResp struct {
		Removed bool `json:"removed"`
	}
	if err := json.Unmarshal(purge.Body.Bytes(), &purgeResp); err != nil {
		t.Fatalf("解析 purge 响应失败: %v", err)
	}
	if !purgeResp.Removed {
		t.Fatalf("purge 应报告已删除: %s", purge.Body.String())
	}

	rec := doRequest(t, h, http.MethodGet, "/vod/movie.mp4", nil)
	if got := rec.Header().Get("X-Cache"); got != "MISS" {
		t.Fatalf("purge 后 X-Cache = %q, 期望 MISS", got)
	}
	if n := origin.count("/vod/movie.mp4"); n != 2 {
		t.Fatalf("源站访问 %d 次, 期望 2 次", n)
	}
}

func TestManagementEndpoints(t *testing.T) {
	origin := newTestOrigin()
	ts := httptest.NewServer(origin)
	defer ts.Close()
	srv := newTestEdge(t, ts.URL, nil)
	h := srv.Handler()

	if rec := doRequest(t, h, http.MethodGet, "/healthz", nil); rec.Code != http.StatusOK {
		t.Fatalf("/healthz 状态 = %d", rec.Code)
	}
	if rec := doRequest(t, h, http.MethodGet, "/status", nil); rec.Code != http.StatusOK {
		t.Fatalf("/status 状态 = %d", rec.Code)
	}
	metrics := doRequest(t, h, http.MethodGet, "/metrics", nil)
	if metrics.Code != http.StatusOK {
		t.Fatalf("/metrics 状态 = %d", metrics.Code)
	}
	if !bytes.Contains(metrics.Body.Bytes(), []byte("skycast_edge_requests_total")) {
		t.Fatal("/metrics 缺少请求计数指标")
	}
	if !bytes.Contains(metrics.Body.Bytes(), []byte("skycast_vod_cache_items")) {
		t.Fatal("/metrics 缺少缓存指标")
	}
}

func TestRangeFromZero(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"bytes=0-", true},
		{"bytes=0-1023", true},
		{"bytes=1024-", false},
		{"", false},
		{"items=0-1", false},
	}
	for _, c := range cases {
		if got := rangeFromZero(c.header); got != c.want {
			t.Fatalf("rangeFromZero(%q) = %v, 期望 %v", c.header, got, c.want)
		}
	}
}

func TestResolveRelative(t *testing.T) {
	if got := resolveRelative("/live/a/b/chunklist.m3u8", "seg-1.ts"); got != "/live/a/b/seg-1.ts" {
		t.Fatalf("相对地址解析错误: %s", got)
	}
	if got := resolveRelative("/live/a/b/chunklist.m3u8", "../c/seg-2.ts?x=1"); got != "/live/a/c/seg-2.ts?x=1" {
		t.Fatalf("上级相对地址解析错误: %s", got)
	}
	if got := resolveRelative("/live/a/b/chunklist.m3u8", "/abs/seg.ts"); got != "/abs/seg.ts" {
		t.Fatalf("绝对路径解析错误: %s", got)
	}
}

// newTestRelay 构造指向 originURL 的 relay 中间层，并返回其 httptest 地址。
func newTestRelay(t *testing.T, originURL string) string {
	t.Helper()
	relay := newTestEdge(t, originURL, func(cfg *config.EdgeConfig) {
		cfg.Role = "relay"
		cfg.Node = "relay-test"
	})
	rs := httptest.NewServer(relay.Handler())
	t.Cleanup(rs.Close)
	return rs.URL
}

func TestRelayChainVOD(t *testing.T) {
	origin := newTestOrigin()
	data := payload(4096)
	origin.files["/vod/movie.mp4"] = data
	ts := httptest.NewServer(origin)
	defer ts.Close()

	relayURL := newTestRelay(t, ts.URL)
	e1 := newTestEdge(t, relayURL, nil)
	e2 := newTestEdge(t, relayURL, nil)

	// 第一个边缘首次拉取：edge MISS，relay 也 MISS，穿透到源站。
	r1 := doRequest(t, e1.Handler(), http.MethodGet, "/vod/movie.mp4", nil)
	if r1.Code != http.StatusOK || !bytes.Equal(r1.Body.Bytes(), data) {
		t.Fatalf("edge1 首次请求失败: code=%d len=%d", r1.Code, r1.Body.Len())
	}
	if got := r1.Header().Get("X-Cache"); got != "MISS" {
		t.Fatalf("edge1 X-Cache = %q, 期望 MISS", got)
	}
	if got := r1.Header().Get("X-Upstream-Cache"); got != "MISS" {
		t.Fatalf("edge1 X-Upstream-Cache = %q, 期望 relay MISS", got)
	}
	if got := r1.Header().Get("X-Upstream-Node"); got != "relay-test" {
		t.Fatalf("edge1 X-Upstream-Node = %q, 期望 relay-test", got)
	}

	// 第二个边缘拉同一对象：edge 仍 MISS，但 relay 已命中，不再回源。
	r2 := doRequest(t, e2.Handler(), http.MethodGet, "/vod/movie.mp4", nil)
	if r2.Code != http.StatusOK || !bytes.Equal(r2.Body.Bytes(), data) {
		t.Fatalf("edge2 请求失败: code=%d len=%d", r2.Code, r2.Body.Len())
	}
	if got := r2.Header().Get("X-Upstream-Cache"); got != "HIT" {
		t.Fatalf("edge2 X-Upstream-Cache = %q, 期望 relay HIT", got)
	}
	if n := origin.count("/vod/movie.mp4"); n != 1 {
		t.Fatalf("源站被访问 %d 次, 期望 1 次（relay 层缓存生效）", n)
	}

	// edge1 本地缓存也命中。
	r3 := doRequest(t, e1.Handler(), http.MethodGet, "/vod/movie.mp4", nil)
	if got := r3.Header().Get("X-Cache"); got != "HIT" {
		t.Fatalf("edge1 二次请求 X-Cache = %q, 期望 HIT", got)
	}
	if n := origin.count("/vod/movie.mp4"); n != 1 {
		t.Fatalf("源站被访问 %d 次, 期望仍为 1 次", n)
	}
}

func TestRelayChainConcurrentFill(t *testing.T) {
	origin := newTestOrigin()
	data := payload(8192)
	origin.files["/vod/hot.mp4"] = data
	origin.setDelay(50 * time.Millisecond)
	ts := httptest.NewServer(origin)
	defer ts.Close()

	relayURL := newTestRelay(t, ts.URL)
	e1 := newTestEdge(t, relayURL, nil)
	e2 := newTestEdge(t, relayURL, nil)

	// 两个边缘同时拉同一对象，relay 层的回源合并应保证源站只被拉一次。
	var wg sync.WaitGroup
	results := make([][]byte, 2)
	for i, h := range []http.Handler{e1.Handler(), e2.Handler()} {
		wg.Add(1)
		go func(idx int, h http.Handler) {
			defer wg.Done()
			rec := doRequest(t, h, http.MethodGet, "/vod/hot.mp4", nil)
			if rec.Code != http.StatusOK {
				t.Errorf("第 %d 个边缘请求状态 = %d", idx, rec.Code)
			}
			results[idx] = append([]byte(nil), rec.Body.Bytes()...)
		}(i, h)
	}
	wg.Wait()
	for i, body := range results {
		if !bytes.Equal(body, data) {
			t.Fatalf("第 %d 个边缘响应体不完整, 长度 %d", i, len(body))
		}
	}
	if n := origin.count("/vod/hot.mp4"); n != 1 {
		t.Fatalf("源站被访问 %d 次, 期望 1 次（relay 同 key 回源合并）", n)
	}
}

func TestRelayChainLiveSegment(t *testing.T) {
	origin := newTestOrigin()
	seg := payload(1024)
	origin.files["/live/app/stream/seg-1.ts"] = seg
	ts := httptest.NewServer(origin)
	defer ts.Close()

	relayURL := newTestRelay(t, ts.URL)
	// 边缘直连模式：分片不落盘，每次都去 relay 拉；缓存压力集中在 relay。
	direct := func(cfg *config.EdgeConfig) { cfg.Live.DirectFromOrigin = true }
	e1 := newTestEdge(t, relayURL, direct)
	e2 := newTestEdge(t, relayURL, direct)

	r1 := doRequest(t, e1.Handler(), http.MethodGet, "/live/app/stream/seg-1.ts", nil)
	if r1.Code != http.StatusOK || !bytes.Equal(r1.Body.Bytes(), seg) {
		t.Fatalf("edge1 分片请求失败: code=%d len=%d", r1.Code, r1.Body.Len())
	}
	if got := r1.Header().Get("X-Cache"); got != "MISS-DIRECT" {
		t.Fatalf("edge1 X-Cache = %q, 期望 MISS-DIRECT", got)
	}
	if got := r1.Header().Get("X-Upstream-Cache"); got != "MISS-TO-ORIGIN" {
		t.Fatalf("edge1 X-Upstream-Cache = %q, 期望 relay MISS-TO-ORIGIN", got)
	}

	r2 := doRequest(t, e2.Handler(), http.MethodGet, "/live/app/stream/seg-1.ts", nil)
	if r2.Code != http.StatusOK || !bytes.Equal(r2.Body.Bytes(), seg) {
		t.Fatalf("edge2 分片请求失败: code=%d len=%d", r2.Code, r2.Body.Len())
	}
	if got := r2.Header().Get("X-Upstream-Cache"); got != "HIT" {
		t.Fatalf("edge2 X-Upstream-Cache = %q, 期望 relay HIT", got)
	}
	if n := origin.count("/live/app/stream/seg-1.ts"); n != 1 {
		t.Fatalf("源站被访问 %d 次, 期望 1 次（relay 分片缓存生效）", n)
	}
}

func TestCORSHeaders(t *testing.T) {
	origin := newTestOrigin()
	origin.files["/vod/movie.mp4"] = payload(1024)
	ts := httptest.NewServer(origin)
	defer ts.Close()
	srv := newTestEdge(t, ts.URL, nil)
	h := srv.Handler()

	// 播放页与边缘不同源，hls.js 跨源拉流依赖 CORS 头。
	rec := doRequest(t, h, http.MethodGet, "/vod/movie.mp4", nil)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, 期望 *", got)
	}
	preflight := doRequest(t, h, http.MethodOptions, "/vod/movie.mp4", nil)
	if preflight.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS 预检状态 = %d, 期望 204", preflight.Code)
	}
	if got := preflight.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("预检响应缺少 CORS 头: %q", got)
	}
}

func TestRelayRoleObservability(t *testing.T) {
	origin := newTestOrigin()
	ts := httptest.NewServer(origin)
	defer ts.Close()
	relay := newTestEdge(t, ts.URL, func(cfg *config.EdgeConfig) {
		cfg.Role = "relay"
		cfg.Node = "relay-test"
	})
	h := relay.Handler()

	status := doRequest(t, h, http.MethodGet, "/status", nil)
	if !bytes.Contains(status.Body.Bytes(), []byte(`"role": "relay"`)) {
		t.Fatalf("/status 缺少 relay 角色: %s", status.Body.String())
	}
	metrics := doRequest(t, h, http.MethodGet, "/metrics", nil)
	if !bytes.Contains(metrics.Body.Bytes(), []byte("skycast_relay_requests_total")) {
		t.Fatal("/metrics 应使用 skycast_relay 前缀")
	}
}
