package edge

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Stats 汇总边缘节点的运行指标，全部使用原子计数，读取无锁。
type Stats struct {
	Requests       atomic.Uint64
	VODHit         atomic.Uint64
	VODMiss        atomic.Uint64
	VODBytesCache  atomic.Uint64
	VODBytesOrigin atomic.Uint64
	VODFillErr     atomic.Uint64
	VODAborted     atomic.Uint64

	LivePlaylist    atomic.Uint64
	LiveSegHit      atomic.Uint64
	LiveSegMiss     atomic.Uint64
	LiveBytesOrigin atomic.Uint64
	PrefetchOK      atomic.Uint64
	PrefetchErr     atomic.Uint64

	OriginErrors atomic.Uint64
}

// snapshot 是 Stats 的可序列化视图。
type snapshot struct {
	Requests        uint64  `json:"requests"`
	VODHit          uint64  `json:"vodHit"`
	VODMiss         uint64  `json:"vodMiss"`
	VODHitRatio     float64 `json:"vodHitRatio"`
	VODBytesCache   uint64  `json:"vodBytesFromCache"`
	VODBytesOrigin  uint64  `json:"vodBytesFromOrigin"`
	VODFillErr      uint64  `json:"vodFillError"`
	VODAborted      uint64  `json:"vodFillAborted"`
	LivePlaylist    uint64  `json:"livePlaylist"`
	LiveSegHit      uint64  `json:"liveSegHit"`
	LiveSegMiss     uint64  `json:"liveSegMiss"`
	LiveBytesOrigin uint64  `json:"liveBytesFromOrigin"`
	PrefetchOK      uint64  `json:"livePrefetchOK"`
	PrefetchErr     uint64  `json:"livePrefetchError"`
	OriginErrors    uint64  `json:"originError"`
}

func (s *Stats) snapshot() snapshot {
	hit, miss := s.VODHit.Load(), s.VODMiss.Load()
	ratio := 0.0
	if total := hit + miss; total > 0 {
		ratio = float64(hit) / float64(total)
	}
	return snapshot{
		Requests:        s.Requests.Load(),
		VODHit:          hit,
		VODMiss:         miss,
		VODHitRatio:     ratio,
		VODBytesCache:   s.VODBytesCache.Load(),
		VODBytesOrigin:  s.VODBytesOrigin.Load(),
		VODFillErr:      s.VODFillErr.Load(),
		VODAborted:      s.VODAborted.Load(),
		LivePlaylist:    s.LivePlaylist.Load(),
		LiveSegHit:      s.LiveSegHit.Load(),
		LiveSegMiss:     s.LiveSegMiss.Load(),
		LiveBytesOrigin: s.LiveBytesOrigin.Load(),
		PrefetchOK:      s.PrefetchOK.Load(),
		PrefetchErr:     s.PrefetchErr.Load(),
		OriginErrors:    s.OriginErrors.Load(),
	}
}

// prometheus 把指标渲染成 Prometheus 文本格式，省掉额外依赖。
func (s *Stats) prometheus(prefix string) string {
	var b strings.Builder
	add := func(name, help string, v float64) {
		fmt.Fprintf(&b, "# HELP %s_%s %s\n# TYPE %s_%s counter\n%s_%s %g\n", prefix, name, help, prefix, name, prefix, name, v)
	}
	snap := s.snapshot()
	add("requests_total", "边缘接收的请求总数", float64(snap.Requests))
	add("vod_hit_total", "点播缓存命中次数", float64(snap.VODHit))
	add("vod_miss_total", "点播缓存未命中次数", float64(snap.VODMiss))
	add("vod_bytes_from_cache_total", "点播从本地缓存发送的字节数", float64(snap.VODBytesCache))
	add("vod_bytes_from_origin_total", "点播从源站拉取的字节数", float64(snap.VODBytesOrigin))
	add("vod_fill_error_total", "点播回源填充失败次数", float64(snap.VODFillErr))
	add("live_playlist_total", "直播播放列表请求次数", float64(snap.LivePlaylist))
	add("live_segment_hit_total", "直播分片缓存命中次数", float64(snap.LiveSegHit))
	add("live_segment_miss_total", "直播分片缓存未命中次数", float64(snap.LiveSegMiss))
	add("live_bytes_from_origin_total", "直播从源站拉取的字节数", float64(snap.LiveBytesOrigin))
	add("live_prefetch_ok_total", "直播分片预取成功次数", float64(snap.PrefetchOK))
	add("live_prefetch_error_total", "直播分片预取失败次数", float64(snap.PrefetchErr))
	add("origin_error_total", "回源错误次数", float64(snap.OriginErrors))
	return b.String()
}

// uptime 是给状态页用的简单计时。
type uptime struct{ started time.Time }

func (u uptime) String() string { return time.Since(u.started).Truncate(time.Second).String() }
