package edge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/matthewliu58/SkyCast/internal/cache"
	"github.com/matthewliu58/SkyCast/internal/logging"
)

// handleLive 处理直播请求。
//
// 直播没有"整片缓存"的概念：播放列表实时回源并改写，分片按 TTL 短缓存。
// 这样既能把回源压力挡在边缘，又能保证直播的实时性。
func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.writeError(w, http.StatusMethodNotAllowed, "只支持 GET/HEAD")
		return
	}
	if strings.EqualFold(path.Ext(r.URL.Path), ".m3u8") {
		s.handleLivePlaylist(w, r)
		return
	}
	s.handleLiveSegment(w, r)
}

// handleLivePlaylist 回源播放列表，把指向源站的绝对地址改写为边缘路径，
// 并异步预取最新的若干分片，降低播放起播延迟。
func (s *Server) handleLivePlaylist(w http.ResponseWriter, r *http.Request) {
	resp, err := s.origin.Fetch(r.Context(), requestTarget(r), "")
	if err != nil {
		s.stats.OriginErrors.Add(1)
		s.writeError(w, http.StatusBadGateway, "回源失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.passThrough(w, r, resp, "BYPASS-PLAYLIST")
		return
	}

	limit := s.cfg.Live.MaxPlaylistBytes
	if limit <= 0 {
		limit = 4 << 20
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		s.stats.OriginErrors.Add(1)
		s.writeError(w, http.StatusBadGateway, "读取播放列表失败: "+err.Error())
		return
	}
	if int64(len(body)) > limit {
		s.stats.OriginErrors.Add(1)
		s.writeError(w, http.StatusBadGateway, "播放列表体积异常")
		return
	}

	rewritten, segments := s.rewritePlaylist(body, r.URL.Path)
	s.stats.LivePlaylist.Add(1)

	h := w.Header()
	h.Set("Content-Type", "application/vnd.apple.mpegurl")
	// 播放列表随直播进度变化，边缘不做缓存。
	h.Set("Cache-Control", "no-cache, no-store, must-revalidate")
	setUpstreamHeaders(h, resp)
	h.Set("X-Cache", "MISS-PLAYLIST")
	h.Set("X-Node", s.cfg.Node)
	h.Set("Content-Length", strconv.Itoa(len(rewritten)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(rewritten)
	}

	if s.cfg.Live.Prefetch > 0 {
		s.prefetchSegments(r.Context(), segments)
	}
}

// handleLiveSegment 拉取单个直播分片：优先读短 TTL 磁盘缓存，未命中则回源并落盘。
// 当 live.directFromOrigin=true 时完全不落盘，直接透传源站流。
func (s *Server) handleLiveSegment(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Live.DirectFromOrigin {
		// 直播直连模式：每个请求都去源站拉，边缘只做转发与播单改写。
		s.stats.LiveSegMiss.Add(1)
		s.proxyOrigin(w, r, "MISS-DIRECT")
		return
	}
	key := liveKey(requestTarget(r))
	ttl := s.cfg.Live.SegmentTTL.Std()

	if f, err := s.live.Open(key); err == nil {
		defer f.Close()
		s.stats.LiveSegHit.Add(1)
		s.serveCacheFile(w, r, f, "HIT")
		return
	}
	if r.Method == http.MethodHead {
		s.proxyOrigin(w, r, "BYPASS-HEAD")
		return
	}
	s.stats.LiveSegMiss.Add(1)

	fl, leader := s.flights.start(key)
	if !leader {
		s.followFill(w, r, key, fl, s.live, "HIT-AFTER-FILL")
		return
	}
	var fillErr error
	defer func() { s.flights.finish(key, fl, fillErr) }()

	item, err := s.fillToStore(r.Context(), s.live, key, requestTarget(r), ttl)
	if err != nil {
		fillErr = err
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		var se *originStatusError
		if errors.As(err, &se) {
			s.writeError(w, se.code, "源站返回 "+se.status)
			return
		}
		if errors.Is(err, cache.ErrTooLarge) {
			s.log.WarnContext(r.Context(), "直播分片超过缓存容量，直连回源", "key", key)
		} else {
			s.log.WarnContext(r.Context(), "直播分片回源失败，直连回源兜底", "key", key, "err", err)
		}
		s.proxyOrigin(w, r, "BYPASS-ERR")
		return
	}
	s.stats.LiveBytesOrigin.Add(uint64(item.Size))

	f, oerr := s.live.Open(key)
	if oerr != nil {
		s.proxyOrigin(w, r, "BYPASS-MISS")
		return
	}
	defer f.Close()
	s.serveCacheFile(w, r, f, "MISS-TO-ORIGIN")
}

// prefetchSegments 预取最新的若干个分片。预取池满时直接放弃，绝不阻塞主流程。
// 预取由播放列表请求触发，链路 ID 随 context 传入，预取日志与触发请求同 ID。
func (s *Server) prefetchSegments(reqCtx context.Context, segments []string) {
	if len(segments) == 0 || s.cfg.Live.DirectFromOrigin {
		// 直连模式下分片不落盘，预取没有意义。
		return
	}
	n := s.cfg.Live.Prefetch
	if n > len(segments) {
		n = len(segments)
	}
	ttl := s.cfg.Live.SegmentTTL.Std()
	for _, target := range segments[len(segments)-n:] {
		select {
		case s.prefetch <- struct{}{}:
		default:
			s.log.DebugContext(reqCtx, "预取池已满，跳过剩余分片")
			return
		}
		go func(target string) {
			defer func() { <-s.prefetch }()
			key := liveKey(target)
			if s.live.Has(key) {
				return
			}
			// 与客户端请求共用回源合并，避免同一分片被重复拉流。
			fl, leader := s.flights.start(key)
			if !leader {
				return
			}
			// 预取是后台任务，不能随客户端请求取消；但保留链路 ID 便于关联日志。
			ctx, cancel := context.WithTimeout(logging.WithTrace(context.Background(), logging.TraceFrom(reqCtx)), 15*time.Second)
			defer cancel()
			item, err := s.fillToStore(ctx, s.live, key, target, ttl)
			s.flights.finish(key, fl, err)
			if err != nil {
				s.stats.PrefetchErr.Add(1)
				s.log.DebugContext(ctx, "直播分片预取失败", "target", target, "err", err)
				return
			}
			s.stats.LiveBytesOrigin.Add(uint64(item.Size))
			s.stats.PrefetchOK.Add(1)
		}(target)
	}
}

// liveKey 用路径（忽略 query）作为直播分片缓存键。
func liveKey(target string) string {
	if i := strings.IndexByte(target, '?'); i >= 0 {
		target = target[:i]
	}
	return "live:" + target
}
