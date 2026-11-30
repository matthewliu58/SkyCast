package edge

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/matthewliu58/SkyCast/internal/cache"
)

// handleVOD 处理点播请求。
//
// 三种路径：
//  1. 命中本地磁盘缓存 -> 直接返回，支持 Range / 条件请求。
//  2. 未命中且是普通 GET -> 单飞回源，边下边发给客户端，同时落盘填充缓存。
//  3. 未命中且带 Range -> 先完成填充再按 Range 切片返回，保证 206 语义正确；
//     若对象超出缓存容量或回源失败，则退化为直连回源。
func (s *Server) handleVOD(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.writeError(w, http.StatusMethodNotAllowed, "只支持 GET/HEAD")
		return
	}
	key := "vod:" + r.URL.Path

	if f, err := s.vod.Open(key); err == nil {
		defer f.Close()
		s.stats.VODHit.Add(1)
		s.stats.VODBytesCache.Add(uint64(f.Size))
		s.serveCacheFile(w, r, f, "HIT")
		return
	}
	if r.Method == http.MethodHead {
		s.proxyOrigin(w, r, "BYPASS-HEAD")
		return
	}
	s.stats.VODMiss.Add(1)

	if r.Header.Get("Range") != "" {
		s.fillThenServe(w, r, key)
		return
	}

	fl, leader := s.flights.start(key)
	if !leader {
		s.followFill(w, r, key, fl, s.vod, "HIT-AFTER-FILL")
		return
	}
	var fillErr error
	defer func() { s.flights.finish(key, fl, fillErr) }()
	fillErr = s.streamFill(w, r, key)
}

// streamFill 边回源边发送给客户端，同时写入缓存临时文件，EOF 后原子落盘。
func (s *Server) streamFill(w http.ResponseWriter, r *http.Request, key string) error {
	resp, err := s.origin.Fetch(r.Context(), requestTarget(r), "")
	if err != nil {
		s.stats.OriginErrors.Add(1)
		s.stats.VODFillErr.Add(1)
		s.writeError(w, http.StatusBadGateway, "回源失败: "+err.Error())
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.passThrough(w, r, resp, "BYPASS-STATUS")
		return nil
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = mime.TypeByExtension(path.Ext(r.URL.Path))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	etag := resp.Header.Get("ETag")

	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Accept-Ranges", "bytes")
	h.Set("X-Cache", "MISS")
	h.Set("X-Node", s.cfg.Node)
	setUpstreamHeaders(h, resp)
	if etag != "" {
		h.Set("ETag", etag)
	}
	if resp.ContentLength >= 0 {
		h.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(http.StatusOK)

	writer, werr := s.vod.NewWriter(key, cache.Meta{ContentType: contentType, ETag: etag})
	if werr != nil {
		// 缓存不可用不应影响业务，退化为纯透传。
		s.log.WarnContext(r.Context(), "创建缓存写入器失败，本次仅透传", "key", key, "err", werr)
		writer = nil
	}
	caching := writer != nil

	buf := make([]byte, 64<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, cwErr := w.Write(buf[:n]); cwErr != nil {
				// 客户端提前断开：放弃本次填充，避免把半截对象写进缓存。
				if caching {
					writer.Abort()
					caching = false
				}
				s.stats.VODAborted.Add(1)
				return cwErr
			}
			s.stats.VODBytesOrigin.Add(uint64(n))
			if caching {
				if _, wwErr := writer.Write(buf[:n]); wwErr != nil {
					if errors.Is(wwErr, cache.ErrTooLarge) {
						s.log.InfoContext(r.Context(), "点播对象超出缓存容量，本次不回填", "key", key)
					} else {
						s.log.WarnContext(r.Context(), "写缓存失败，本次不回填", "key", key, "err", wwErr)
					}
					writer.Abort()
					caching = false
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if caching {
				writer.Abort()
			}
			s.stats.VODFillErr.Add(1)
			s.log.WarnContext(r.Context(), "回源传输中断", "key", key, "err", rerr)
			return rerr
		}
	}
	if caching {
		if _, err := writer.Commit(); err != nil {
			s.log.WarnContext(r.Context(), "点播缓存落盘失败", "key", key, "err", err)
		}
	}
	return nil
}

// fillThenServe 先完成整体回源落盘，再用 http.ServeContent 按 Range 切片返回。
func (s *Server) fillThenServe(w http.ResponseWriter, r *http.Request, key string) {
	fl, leader := s.flights.start(key)
	if !leader {
		s.followFill(w, r, key, fl, s.vod, "HIT-AFTER-FILL")
		return
	}
	var fillErr error
	defer func() { s.flights.finish(key, fl, fillErr) }()

	item, err := s.fillToStore(r.Context(), s.vod, key, requestTarget(r), 0)
	if err != nil {
		fillErr = err
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if errors.Is(err, cache.ErrTooLarge) {
			s.log.InfoContext(r.Context(), "点播对象超出缓存容量，直连回源", "key", key)
			s.proxyOrigin(w, r, "BYPASS")
			return
		}
		var se *originStatusError
		if errors.As(err, &se) {
			s.stats.VODFillErr.Add(1)
			s.writeError(w, se.code, "源站返回 "+se.status)
			return
		}
		s.stats.VODFillErr.Add(1)
		s.log.WarnContext(r.Context(), "点播回源填充失败，直连回源兜底", "key", key, "err", err)
		s.proxyOrigin(w, r, "BYPASS")
		return
	}
	s.stats.VODBytesOrigin.Add(uint64(item.Size))

	f, oerr := s.vod.Open(key)
	if oerr != nil {
		s.proxyOrigin(w, r, "BYPASS-MISS")
		return
	}
	defer f.Close()
	s.serveCacheFile(w, r, f, "MISS-TO-ORIGIN")
}

// followFill 等待 leader 完成填充后从磁盘读取；等待超时或填充失败则直连回源。
func (s *Server) followFill(w http.ResponseWriter, r *http.Request, key string, fl *flight, store *cache.Store, state string) {
	wait := s.cfg.FillWait.Std()
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-fl.done:
	case <-r.Context().Done():
		return
	case <-timer.C:
		s.log.WarnContext(r.Context(), "等待同 key 填充超时，直连回源", "key", key, "wait", wait.String())
		s.proxyOrigin(w, r, "BYPASS-WAIT")
		return
	}
	if fl.err != nil {
		s.proxyOrigin(w, r, "BYPASS-ERR")
		return
	}
	f, err := store.Open(key)
	if err != nil {
		s.proxyOrigin(w, r, "BYPASS-MISS")
		return
	}
	defer f.Close()
	s.serveCacheFile(w, r, f, state)
}

// fillToStore 完整回源并写入缓存，供直播分片与大文件 Range 场景使用。
func (s *Server) fillToStore(ctx context.Context, store *cache.Store, key, target string, ttl time.Duration) (cache.Item, error) {
	resp, err := s.origin.Fetch(ctx, target, "")
	if err != nil {
		s.stats.OriginErrors.Add(1)
		return cache.Item{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return cache.Item{}, &originStatusError{code: resp.StatusCode, status: resp.Status}
	}
	writer, err := store.NewWriter(key, cache.Meta{
		ContentType: resp.Header.Get("Content-Type"),
		ETag:        resp.Header.Get("ETag"),
		TTL:         ttl,
	})
	if err != nil {
		return cache.Item{}, err
	}
	if _, err := io.Copy(writer, resp.Body); err != nil {
		writer.Abort()
		return cache.Item{}, err
	}
	return writer.Commit()
}
