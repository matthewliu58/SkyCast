package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/matthewliu58/SkyCast/internal/logging"
)

// OriginClient 负责向上游（源站或 relay）回源，支持配置多个上游做顺序故障转移。
//
// 注意：这里不使用 http.Client.Timeout，因为它会连响应体一起掐断；
// 大文件回源必须允许长时间传输。头部停滞由 ResponseHeaderTimeout 保护，
// 整体生命周期由调用方传入的 ctx（通常是客户端请求的 ctx）决定。
type OriginClient struct {
	bases  []string
	hosts  map[string]bool
	ua     string
	client *http.Client
}

// NewOriginClient 构造回源客户端。bases 形如 http://127.0.0.1:9000，
// role 决定 User-Agent（edge / relay），便于上游日志区分请求来源。
func NewOriginClient(bases []string, timeout time.Duration, role string) *OriginClient {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ua := "SkyCast-Edge/1.0"
	if role == "relay" {
		ua = "SkyCast-Relay/1.0"
	}
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: timeout,
		// 视频对象不需要压缩，关闭可避免多一层 CPU 与语义歧义。
		DisableCompression: true,
	}
	hosts := make(map[string]bool, len(bases))
	for _, b := range bases {
		if u, err := url.Parse(b); err == nil {
			hosts[u.Host] = true
		}
	}
	return &OriginClient{
		bases:  bases,
		hosts:  hosts,
		ua:     ua,
		client: &http.Client{Transport: tr},
	}
}

// Fetch 拉取源站资源，target 是请求 URI（路径 + 可选 query）。
func (o *OriginClient) Fetch(ctx context.Context, target, rangeHeader string) (*http.Response, error) {
	if len(o.bases) == 0 {
		return nil, errors.New("没有配置源站")
	}
	var lastErr error
	for _, base := range o.bases {
		u := base + target
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", o.ua)
		// 链路 ID 逐层透传：edge -> relay -> 源站共享同一个 X-Request-ID。
		if trace := logging.TraceFrom(ctx); trace != "" {
			req.Header.Set(logging.HeaderRequestID, trace)
		}
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		resp, err := o.client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("回源 %s 失败: %w", u, err)
			continue
		}
		// 5xx 视为该源站异常，尚有备用源站时切换。
		if resp.StatusCode >= 500 && len(o.bases) > 1 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("源站 %s 返回 %s", u, resp.Status)
			continue
		}
		return resp, nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用源站")
	}
	return nil, lastErr
}

// RewriteTarget 判断 raw（播放列表里可能出现的一行 URL）是否指向源站，
// 若是则返回等价的边缘侧目标路径。
func (o *OriginClient) RewriteTarget(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	if !o.hosts[u.Host] {
		return "", false
	}
	target := u.EscapedPath()
	if target == "" {
		target = "/"
	}
	if u.RawQuery != "" {
		target += "?" + u.RawQuery
	}
	return target, true
}

// Bases 返回配置的源站列表（只读用途，如状态页展示）。
func (o *OriginClient) Bases() []string { return append([]string(nil), o.bases...) }

// originStatusError 保留源站的非 200 状态码，便于原样透传给客户端。
type originStatusError struct {
	code   int
	status string
}

func (e *originStatusError) Error() string { return "源站返回 " + e.status }
