// Command pullcli 是一个最小的命令行拉流客户端：
// 从源站 /api/streams 发现流 ID（或用 -stream 指定），经 edge 拉取 HLS 直播流
// （链路：pullcli -> edge -> relay -> 源站），逐分片打印缓存命中路径与请求 ID，
// 可选把分片落盘。用于无浏览器场景验证完整的推流/拉流链路。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func main() {
	var (
		edgeBase   = flag.String("edge", "http://127.0.0.1:8081", "edge 节点地址（拉流入口）")
		originBase = flag.String("origin", "http://127.0.0.1:9100", "源站地址（-stream 为空时用于发现流 ID）")
		streamID   = flag.String("stream", "", "流 ID，如 app/live-1a2b3c4d；为空则自动发现源站上第一路活跃流")
		variant    = flag.String("variant", "", "清晰度名称（如 360p），为空选最低码率")
		dur        = flag.Duration("duration", 15*time.Second, "拉流时长")
		outDir     = flag.String("out", "", "分片保存目录，为空则只拉不存")
		poll       = flag.Duration("poll", 500*time.Millisecond, "播放列表轮询间隔")
	)
	flag.Parse()

	client := &http.Client{Timeout: 10 * time.Second}

	id := strings.Trim(*streamID, "/")
	if id == "" {
		var err error
		id, err = discoverStream(client, strings.TrimRight(*originBase, "/"))
		if err != nil {
			fatal(err)
		}
		fmt.Printf("发现流 ID: %s（来自源站 /api/streams）\n", id)
	}

	masterURL := strings.TrimRight(*edgeBase, "/") + "/live/" + id + "/master.m3u8"
	master, hdr, err := getWithRetry(client, masterURL, 20, *poll)
	if err != nil {
		fatal(fmt.Errorf("拉取母列表失败: %w", err))
	}
	fmt.Printf("母列表: %s\n请求 ID: %s\n", masterURL, hdr.Get("X-Request-ID"))

	rends := parseMaster(master, masterURL)
	if len(rends) == 0 {
		fatal(errors.New("母列表中没有可用清晰度"))
	}
	r := pickRendition(rends, *variant)
	fmt.Printf("选择清晰度: %s（码率 %d bps）\n播放列表: %s\n", r.name, r.bandwidth, r.url)

	if *outDir != "" {
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			fatal(err)
		}
	}

	deadline := time.Now().Add(*dur)
	lastSeq := -1
	var total, bytes, hits, misses int64
	var firstTrace, lastTrace string
	ended := false
	for time.Now().Before(deadline) {
		body, _, err := get(client, r.url)
		if err != nil {
			// 直播列表偶发不可读（源站正在轮转），下一轮重试即可。
			time.Sleep(*poll)
			continue
		}
		seq, segs, end := parseMedia(body, r.url)
		ended = end
		for i, seg := range segs {
			n := seq + i
			if n <= lastSeq {
				continue
			}
			data, h, err := get(client, seg)
			if err != nil {
				continue // 分片尚未就绪/已被清理，不推进 lastSeq，下轮再试
			}
			lastSeq = n
			total++
			bytes += int64(len(data))
			cache := h.Get("X-Cache")
			if cache == "HIT" {
				hits++
			} else {
				misses++
			}
			trace := h.Get("X-Request-ID")
			if firstTrace == "" {
				firstTrace = trace
			}
			lastTrace = trace
			fmt.Printf("分片 #%d  %8d B  cache=%-13s node=%s upstream=%s/%s trace=%s\n",
				n, len(data), cache, h.Get("X-Node"),
				h.Get("X-Upstream-Cache"), h.Get("X-Upstream-Node"), trace)
			if *outDir != "" {
				name := fmt.Sprintf("%s-%d.ts", strings.ReplaceAll(id, "/", "_"), n)
				if err := os.WriteFile(filepath.Join(*outDir, name), data, 0o644); err != nil {
					fatal(err)
				}
			}
		}
		if ended && lastSeq >= seq+len(segs)-1 {
			break // 点播/直播已结束且分片全部拉完
		}
		time.Sleep(*poll)
	}

	if total == 0 {
		fatal(errors.New("未拉到任何分片，请确认推流仍在进行、流 ID 是否正确"))
	}
	fmt.Printf("\n拉流完成: %d 个分片, %d 字节, HIT=%d MISS=%d, 结束标记=%v\n", total, bytes, hits, misses, ended)
	fmt.Printf("链路日志反查（三层同 ID）:\n  curl -s '%s/logs?trace=%s'\n", strings.TrimRight(*edgeBase, "/"), firstTrace)
	if lastTrace != firstTrace {
		fmt.Printf("  curl -s '%s/logs?trace=%s'\n", strings.TrimRight(*edgeBase, "/"), lastTrace)
	}
}

// discoverStream 查询源站 /api/streams，返回第一路活跃流的流 ID。
func discoverStream(client *http.Client, originBase string) (string, error) {
	body, _, err := get(client, originBase+"/api/streams")
	if err != nil {
		return "", fmt.Errorf("查询源站流列表失败: %w", err)
	}
	id, err := pickActiveStream(body)
	if err != nil {
		return "", err
	}
	return id, nil
}

// pickActiveStream 从 /api/streams 响应里挑第一路活跃流。
func pickActiveStream(body []byte) (string, error) {
	var resp struct {
		Streams []struct {
			ID     string `json:"id"`
			Stream string `json:"stream"`
			Active bool   `json:"active"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("解析流列表失败: %w", err)
	}
	for _, s := range resp.Streams {
		if s.Active {
			if s.ID != "" {
				return s.ID, nil
			}
			return s.Stream, nil
		}
	}
	return "", errors.New("源站当前没有活跃流，请先推流（pushcli 或网页推流页）")
}

type rendition struct {
	name      string
	bandwidth int64
	url       string
}

// parseMaster 解析母列表：#EXT-X-STREAM-INF 的下一行是清晰度播放列表地址，
// 相对地址按母列表 URL 解析成绝对地址。
func parseMaster(body []byte, masterURL string) []rendition {
	base, err := url.Parse(masterURL)
	if err != nil {
		return nil
	}
	var out []rendition
	lines := strings.Split(string(body), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF") {
			continue
		}
		var bw int64
		for _, part := range strings.Split(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"), ",") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(part), "BANDWIDTH="); ok {
				bw, _ = strconv.ParseInt(v, 10, 64)
			}
		}
		// 找下一行非空、非注释的 URI。
		for j := i + 1; j < len(lines); j++ {
			uri := strings.TrimSpace(lines[j])
			if uri == "" || strings.HasPrefix(uri, "#") {
				continue
			}
			ref, err := url.Parse(uri)
			if err != nil {
				break
			}
			abs := base.ResolveReference(ref).String()
			name := strings.TrimSuffix(path.Base(ref.Path), path.Ext(ref.Path))
			if name == "index" {
				// 源站产物是 <档位>/index.m3u8，用目录名作清晰度名更直观。
				name = path.Base(path.Dir(ref.Path))
			}
			out = append(out, rendition{name: name, bandwidth: bw, url: abs})
			i = j
			break
		}
	}
	return out
}

// pickRendition 按名称子串选清晰度；未指定时选最低码率（演示拉流省带宽）。
func pickRendition(rends []rendition, want string) rendition {
	if want != "" {
		for _, r := range rends {
			if strings.Contains(strings.ToLower(r.name), strings.ToLower(want)) ||
				strings.Contains(strings.ToLower(r.url), strings.ToLower(want)) {
				return r
			}
		}
	}
	best := rends[0]
	for _, r := range rends[1:] {
		if r.bandwidth < best.bandwidth {
			best = r
		}
	}
	return best
}

// parseMedia 解析媒体播放列表：返回起始序号、分片绝对地址列表、是否带结束标记。
func parseMedia(body []byte, playlistURL string) (seq int, segs []string, ended bool) {
	base, err := url.Parse(playlistURL)
	if err != nil {
		return 0, nil, false
	}
	for _, raw := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			seq, _ = strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
		case line == "#EXT-X-ENDLIST":
			ended = true
		case strings.HasPrefix(line, "#"):
			continue
		default:
			ref, err := url.Parse(line)
			if err != nil {
				continue
			}
			segs = append(segs, base.ResolveReference(ref).String())
		}
	}
	return seq, segs, ended
}

// get 发起 GET 并读完响应体；非 200 视为错误（带上状态码便于定位）。
func get(client *http.Client, u string) ([]byte, http.Header, error) {
	resp, err := client.Get(u)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.Header, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.Header, fmt.Errorf("GET %s -> %d", u, resp.StatusCode)
	}
	return body, resp.Header, nil
}

// getWithRetry 轮询等待资源就绪（推流刚建立时母列表可能还没生成）。
func getWithRetry(client *http.Client, u string, tries int, wait time.Duration) ([]byte, http.Header, error) {
	var lastErr error
	for i := 0; i < tries; i++ {
		body, hdr, err := get(client, u)
		if err == nil {
			return body, hdr, nil
		}
		lastErr = err
		time.Sleep(wait)
	}
	return nil, nil, lastErr
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "pullcli: %v\n", err)
	os.Exit(1)
}
