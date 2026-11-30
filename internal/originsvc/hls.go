package originsvc

import (
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// hlsHandler 分发转码产物：<mediaDir>/<app>/<stream>/<variant|master>.m3u8 与分片。
func (s *Server) hlsHandler() http.Handler {
	root := filepath.Clean(s.cfg.MediaDir)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "只支持 GET/HEAD", http.StatusMethodNotAllowed)
			return
		}
		rel := strings.TrimPrefix(r.URL.Path, "/live/")
		// path.Clean 去掉 ../ 之类的穿越片段，再拼回受限根目录。
		rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
		if rel == "" || rel == "." {
			http.NotFound(w, r)
			return
		}
		ext := strings.ToLower(path.Ext(rel))
		if ext != ".m3u8" && ext != ".ts" {
			http.NotFound(w, r)
			return
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		if !strings.HasPrefix(full, root+string(os.PathSeparator)) {
			http.NotFound(w, r)
			return
		}

		f, err := os.Open(full)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil || fi.IsDir() {
			http.NotFound(w, r)
			return
		}

		switch ext {
		case ".m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// 直播播放列表随时在变，禁止中间层缓存。
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		case ".ts":
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", s.cfg.SegmentSeconds))
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		// 拉流访问日志带上游透传的链路 ID，与 edge/relay 同 ID 可关联。
		s.log.InfoContext(r.Context(), "HLS 分发", "path", r.URL.Path, "size", fi.Size())
		http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
	})
}

type streamView struct {
	ID        string   `json:"id"` // 流 ID：拉流唯一凭证，播放地址 /live/<id>/master.m3u8
	Stream    string   `json:"stream"`
	Status    string   `json:"status"`
	Active    bool     `json:"active"`
	HasAudio  bool     `json:"hasAudio"`
	BytesIn   int64    `json:"bytesIn"`
	UptimeSec int64    `json:"uptimeSec"`
	Variants  []string `json:"variants"`
	Playlist  string   `json:"playlist"`
	Trace     string   `json:"trace"` // 推流会话 ID，可反查源站日志
	Error     string   `json:"error,omitempty"`
}

// handleStreams 返回推流状态，供网页端展示与控制台排障。
func (s *Server) handleStreams(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		s.writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "只支持 GET"})
		return
	}
	s.mu.Lock()
	views := make([]streamView, 0, len(s.streams))
	for _, st := range s.streams {
		status, _ := st.Status.Load().(string)
		errMsg, _ := st.LastErr.Load().(string)
		view := streamView{
			ID:        st.App + "/" + st.Name,
			Stream:    st.App + "/" + st.Name,
			Status:    status,
			Active:    st.Active.Load(),
			HasAudio:  st.HasAudio,
			BytesIn:   st.BytesIn.Load(),
			UptimeSec: int64(time.Since(st.Started).Seconds()),
			Variants:  renditionNames(s.opts.Ladder),
			Playlist:  fmt.Sprintf("/live/%s/%s/master.m3u8", st.App, st.Name),
			Trace:     st.Trace,
			Error:     errMsg,
		}
		if !view.Active {
			// 结束后不再展示运行时长，避免误读。
			view.UptimeSec = 0
		}
		views = append(views, view)
	}
	s.mu.Unlock()

	sort.Slice(views, func(i, j int) bool { return views[i].Stream < views[j].Stream })
	s.writeJSON(w, http.StatusOK, map[string]any{
		"streams": views,
		"count":   len(views),
		"ladder":  renditionNames(s.opts.Ladder),
	})
}

// webHandler 托管内置网页客户端（推流页 / 播放页）。
func (s *Server) webHandler() http.Handler {
	dir := s.cfg.WebDir
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintf(w, "未找到网页目录 %q。\n请在项目根目录启动，或通过 -web 指定 web/ 目录。\n", dir)
		})
	}
	fs := http.FileServer(http.Dir(dir))
	index := filepath.Join(dir, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "" {
			http.ServeFile(w, r, index)
			return
		}
		fs.ServeHTTP(w, r)
	})
}
