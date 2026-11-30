// Command mockorigin 是一个极简的"源站"，仅用于本地联调与端到端验证：
//
//	/vod/<path>                              本地目录里的点播文件（支持 Range）
//	/live/<app>/<stream>/index.m3u8          母播放列表（故意使用指向源站的绝对地址）
//	/live/<app>/<stream>/chunklist.m3u8      滚动媒体播放列表
//	/live/<app>/<stream>/seg-<n>.ts          合成的 TS 分片
//	/stats                                   各路径回源次数（用于验证边缘缓存是否生效）
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

func main() {
	var (
		listen   = flag.String("listen", ":9000", "监听地址")
		vodDir   = flag.String("vod", "./testdata/vod", "点播文件根目录")
		seedMB   = flag.Int("seed", 8, "启动时生成一个 N MB 的示例点播文件，0 表示不生成")
		segDur   = flag.Duration("segDur", 2*time.Second, "直播分片时长")
		segBytes = flag.Int("segBytes", 256<<10, "直播分片大小（字节）")
		window   = flag.Int("window", 5, "直播播放列表保留的分片数")
		delay    = flag.Duration("delay", 0, "每个请求的模拟源站延迟，用于观察边缘回源耗时")
	)
	flag.Parse()

	if err := seedVOD(*vodDir, *seedMB); err != nil {
		log.Fatalf("mockorigin: 生成示例点播文件失败: %v", err)
	}

	src := &liveSource{
		segDur:   *segDur,
		segBytes: *segBytes,
		window:   *window,
		origin:   time.Now(),
		hits:     make(map[string]int),
	}
	mux := http.NewServeMux()
	mux.Handle("/vod/", http.StripPrefix("/vod", http.FileServer(http.Dir(*vodDir))))
	mux.HandleFunc("/live/", src.handleLive)
	mux.HandleFunc("/stats", src.handleStats)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "role": "origin"})
	})

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// 统一在这里计数，/stats 才能反映真实的回源次数（含点播）。
		src.count(r.URL.Path)
		if *delay > 0 {
			time.Sleep(*delay)
		}
		mux.ServeHTTP(w, r)
		log.Printf("[origin] %s %s%s range=%q cost=%s", r.Method, r.URL.Path, querySuffix(r), r.Header.Get("Range"), time.Since(start).Truncate(time.Millisecond))
	})

	log.Printf("mockorigin 启动: listen=%s vodDir=%s segDur=%s segBytes=%d window=%d", *listen, *vodDir, *segDur, *segBytes, *window)
	srv := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("mockorigin: %v", err)
	}
}

func querySuffix(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

// liveSource 用挂钟时间模拟一条持续的直播流。
type liveSource struct {
	segDur   time.Duration
	segBytes int
	window   int
	origin   time.Time

	mu   sync.Mutex
	hits map[string]int
}

func (l *liveSource) count(path string) {
	l.mu.Lock()
	l.hits[path]++
	l.mu.Unlock()
}

func (l *liveSource) handleStats(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	hits := make(map[string]int, len(l.hits))
	for k, v := range l.hits {
		hits[k] = v
	}
	l.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"hits": hits, "segDurSeconds": int(l.segDur.Seconds())})
}

func (l *liveSource) handleLive(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/live/"), "/")
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	app, stream, file := parts[0], parts[1], parts[2]

	switch {
	case file == "index.m3u8":
		// 母列表使用指向源站的绝对地址，用来验证边缘的改写逻辑。
		child := fmt.Sprintf("http://%s/live/%s/%s/chunklist.m3u8", r.Host, app, stream)
		body := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\n" + child + "\n"
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(body))

	case file == "chunklist.m3u8":
		body := l.playlist(time.Now())
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(body))

	case strings.HasPrefix(file, "seg-") && strings.HasSuffix(file, ".ts"):
		seq, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(file, "seg-"), ".ts"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		buf := segmentBytes(seq, l.segBytes)
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Content-Length", strconv.Itoa(len(buf)))
		w.Header().Set("Cache-Control", "max-age=60")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(buf)

	default:
		http.NotFound(w, r)
	}
}

// playlist 生成滚动的媒体播放列表：窗口为最近 window 个分片。
func (l *liveSource) playlist(now time.Time) string {
	cur := int64(now.Sub(l.origin) / l.segDur)
	first := cur - int64(l.window) + 1
	if first < 0 {
		first = 0
	}
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(l.segDur.Seconds()+0.5))
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", first)
	for seq := first; seq <= cur; seq++ {
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n", l.segDur.Seconds())
		fmt.Fprintf(&b, "seg-%d.ts\n", seq)
	}
	return b.String()
}

// segmentBytes 生成确定性的伪 TS 数据：每 188 字节一个同步字节 0x47。
func segmentBytes(seq int64, size int) []byte {
	if size <= 0 {
		size = 1 << 10
	}
	buf := make([]byte, size)
	for i := 0; i < size; i += 188 {
		buf[i] = 0x47
	}
	if size >= 9 {
		binary.BigEndian.PutUint64(buf[1:9], uint64(seq))
	}
	seed := uint32(seq)*2654435761 + 12345
	for i := 9; i < size; i++ {
		if i%188 == 0 {
			continue
		}
		seed = seed*1664525 + 1013904223
		buf[i] = byte(seed >> 24)
	}
	return buf
}

// seedVOD 在点播目录里生成一个确定性的示例文件，便于直接演示 Range 与缓存。
func seedVOD(dir string, sizeMB int) error {
	if sizeMB <= 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	name := fmt.Sprintf("sample-%dmb.mp4", sizeMB)
	path := filepath.Join(dir, name)
	if st, err := os.Stat(path); err == nil && st.Size() == int64(sizeMB)<<20 {
		return nil
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	rnd := rand.New(rand.NewSource(20261130))
	buf := make([]byte, 256<<10)
	remaining := int64(sizeMB) << 20
	for remaining > 0 {
		n := int64(len(buf))
		if n > remaining {
			n = remaining
		}
		if _, err := rnd.Read(buf[:n]); err != nil {
			return err
		}
		// 每 188 字节打一个同步字节，让文件看起来像 TS 流。
		for i := 0; i < int(n); i += 188 {
			buf[i] = 0x47
		}
		if _, err := f.Write(buf[:n]); err != nil {
			return err
		}
		remaining -= n
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}
