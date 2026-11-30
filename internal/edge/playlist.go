package edge

import (
	"path"
	"strings"
)

// rewritePlaylist 改写 HLS 播放列表，使播放器后续请求都落在边缘节点上。
//
// 规则：
//   - 以 # 开头的行（标签）原样保留，空行保留；
//   - 指向源站的绝对地址改写为等价的边缘路径（路径 + query）；
//   - 相对地址保持原样——客户端以边缘播放列表地址为基准解析，仍指向本节点；
//   - 指向其它域名的绝对地址不处理（例如第三方广告插播），避免破坏语义。
//
// 返回值第二个元素是播放列表中出现的最新分片路径，用于预取。
func (s *Server) rewritePlaylist(body []byte, basePath string) ([]byte, []string) {
	text := strings.ReplaceAll(string(body), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	segments := make([]string, 0, len(lines))

	for i, line := range lines {
		item := strings.TrimSpace(line)
		if item == "" || strings.HasPrefix(item, "#") {
			continue
		}
		if target, ok := s.origin.RewriteTarget(item); ok {
			lines[i] = target
			if isSegment(target) {
				segments = append(segments, target)
			}
			continue
		}
		if isAbsoluteURL(item) {
			continue
		}
		if isSegment(item) {
			segments = append(segments, resolveRelative(basePath, item))
		}
	}
	return []byte(strings.Join(lines, "\n")), segments
}

// isSegment 判断一个 URI 是否是媒体分片（而不是子播放列表）。
func isSegment(uri string) bool {
	clean := uri
	if i := strings.IndexByte(clean, '?'); i >= 0 {
		clean = clean[:i]
	}
	return !strings.EqualFold(path.Ext(clean), ".m3u8")
}

// isAbsoluteURL 判断是否是带 scheme 的绝对地址。
func isAbsoluteURL(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// resolveRelative 把播放列表中的相对地址解析为边缘路径。
func resolveRelative(basePath, ref string) string {
	if ref == "" {
		return basePath
	}
	query := ""
	if i := strings.IndexByte(ref, '?'); i >= 0 {
		query = ref[i:]
		ref = ref[:i]
	}
	if strings.HasPrefix(ref, "/") {
		return ref + query
	}
	return path.Join(path.Dir(basePath), ref) + query
}
