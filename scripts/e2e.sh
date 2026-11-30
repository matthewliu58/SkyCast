#!/usr/bin/env bash
# SkyCast 端到端验证脚本：拉起源站 + 边缘节点 + HTTP DNS，验证点播缓存、直播回源与 DNS 调度。
set -euo pipefail
trap 'printf "\033[31m脚本在第 %s 行意外失败（退出码 %s）\033[0m\n" "$LINENO" "$?" >&2' ERR

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/bin"
LOG_DIR="$ROOT/.e2e"
WORK="$(mktemp -d)"
ORIGIN_PORT="${ORIGIN_PORT:-9000}"
EDGE_PORT="${EDGE_PORT:-8080}"
DNS_PORT="${DNS_PORT:-8053}"
VOD_FILE="sample-1mb.mp4"

PIDS=()
cleanup() {
	for pid in "${PIDS[@]:-}"; do
		[[ -n "${pid:-}" ]] && kill "$pid" 2>/dev/null || true
	done
	wait 2>/dev/null || true
	rm -rf "$WORK"
}
trap cleanup EXIT

ok() { printf '  \033[32m✓\033[0m %s\n' "$*"; }
fail() {
	printf '  \033[31m✗ %s\033[0m\n' "$*" >&2
	printf '\n--- 边缘日志（尾部） ---\n' >&2
	tail -n 30 "$LOG_DIR/edge.log" >&2 || true
	exit 1
}
step() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }

wait_http() {
	local url="$1" name="$2"
	for _ in $(seq 1 75); do
		if curl -fsS "$url" >/dev/null 2>&1; then
			ok "$name 就绪"
			return 0
		fi
		sleep 0.2
	done
	fail "$name 启动失败 ($url)"
}

origin_hits() {
	local path="$1"
	curl -fsS "http://127.0.0.1:$ORIGIN_PORT/stats" |
		tr ',' '\n' | grep -F "\"$path\"" | cut -d: -f2 | tr -dc '0-9'
}

step "编译"
mkdir -p "$BIN" "$LOG_DIR"
(cd "$ROOT" && go build -o "$BIN/mockorigin" ./cmd/mockorigin)
(cd "$ROOT" && go build -o "$BIN/edge" ./cmd/edge)
(cd "$ROOT" && go build -o "$BIN/httpdns" ./cmd/httpdns)
ok "三个可执行文件已生成到 bin/"

step "启动组件"
"$BIN/mockorigin" -listen ":$ORIGIN_PORT" -vod "$WORK/vod" -seed 1 -delay 20ms >"$LOG_DIR/origin.log" 2>&1 &
PIDS+=($!)
(
	cd "$WORK" &&
		exec "$BIN/edge" -config "$ROOT/config/edge.json" \
			-listen ":$EDGE_PORT" -origin "http://127.0.0.1:$ORIGIN_PORT" -node edge-e2e
) >"$LOG_DIR/edge.log" 2>&1 &
PIDS+=($!)
"$BIN/httpdns" -config "$ROOT/config/dns.json" -listen ":$DNS_PORT" >"$LOG_DIR/httpdns.log" 2>&1 &
PIDS+=($!)

wait_http "http://127.0.0.1:$ORIGIN_PORT/healthz" "源站"
wait_http "http://127.0.0.1:$EDGE_PORT/healthz" "边缘节点"
wait_http "http://127.0.0.1:$DNS_PORT/healthz" "HTTP DNS"

step "点播：首次未命中回源，二次命中本地磁盘缓存"
VOD_URL="http://127.0.0.1:$EDGE_PORT/vod/$VOD_FILE"
curl -fsS -D "$WORK/h1.h" -o "$WORK/f1.bin" "$VOD_URL" || fail "首次点播请求失败"
grep -qi '^x-cache: MISS' "$WORK/h1.h" || fail "首次请求 X-Cache 应为 MISS"
ok "首次请求回源（X-Cache: MISS）"

curl -fsS -D "$WORK/h2.h" -o "$WORK/f2.bin" "$VOD_URL" || fail "二次点播请求失败"
grep -qi '^x-cache: HIT' "$WORK/h2.h" || fail "二次请求 X-Cache 应为 HIT"
cmp -s "$WORK/f1.bin" "$WORK/f2.bin" || fail "两次响应内容不一致"
ok "二次请求命中缓存（X-Cache: HIT）"

hits="$(origin_hits "/vod/$VOD_FILE")"
[[ "$hits" == "1" ]] || fail "源站被访问 $hits 次，期望 1 次"
ok "源站只被访问 1 次（缓存生效）"

step "点播：Range 请求（拖动进度条）"
curl -fsS -D "$WORK/h3.h" -H 'Range: bytes=1024-2047' -o "$WORK/f3.bin" "$VOD_URL" || fail "Range 请求失败"
grep -qi '^content-range: bytes 1024-2047/' "$WORK/h3.h" || fail "缺少正确的 Content-Range"
size="$(wc -c <"$WORK/f3.bin" | tr -d ' ')"
[[ "$size" == "1024" ]] || fail "Range 响应长度 ${size}，期望 1024"
grep -qi '^x-cache: HIT' "$WORK/h3.h" || fail "Range 请求应命中缓存"
ok "返回 206 + Content-Range，长度 1024"

step "点播：并发同对象请求只回源一次"
curl -fsS -X POST "http://127.0.0.1:$EDGE_PORT/admin/purge?path=/vod/$VOD_FILE" >/dev/null
base="$(origin_hits "/vod/$VOD_FILE")"
CURL_PIDS=()
for i in $(seq 1 6); do
	curl -fsS -o "$WORK/c$i.bin" "$VOD_URL" &
	CURL_PIDS+=($!)
done
# 只等待这些 curl，不能 wait 全部子进程（会把后台服务一起等）。
for pid in "${CURL_PIDS[@]}"; do
	wait "$pid"
done
for i in $(seq 1 6); do
	cmp -s "$WORK/f1.bin" "$WORK/c$i.bin" || fail "并发第 $i 个响应内容不一致"
done
after="$(origin_hits "/vod/$VOD_FILE")"
[[ $((after - base)) -eq 1 ]] || fail "并发期间源站增量 $((after - base)) 次，期望 1 次"
ok "6 个并发请求只触发 1 次回源"

step "直播：母列表改写 + 分片直连源站（directFromOrigin）"
LIVE_BASE="http://127.0.0.1:$EDGE_PORT/live/app/stream"
curl -fsS -o "$WORK/master.m3u8" "$LIVE_BASE/index.m3u8" || fail "获取母列表失败"
grep -q '/live/app/stream/chunklist.m3u8' "$WORK/master.m3u8" || fail "母列表未改写到边缘路径"
if grep -q "127.0.0.1:$ORIGIN_PORT" "$WORK/master.m3u8"; then
	fail "母列表仍包含源站地址"
fi
ok "母列表中的源站绝对地址已改写为边缘路径"

curl -fsS -o "$WORK/media.m3u8" "$LIVE_BASE/chunklist.m3u8" || fail "获取媒体播放列表失败"
SEG="$(grep -E '^seg-[0-9]+\.ts$' "$WORK/media.m3u8" | tail -1)"
[[ -n "$SEG" ]] || fail "媒体播放列表中没有分片"
ok "媒体播放列表包含分片 $SEG"

SEG_URL="$LIVE_BASE/$SEG"
curl -fsS -D "$WORK/s1.h" -o "$WORK/s1.ts" "$SEG_URL" || fail "拉取直播分片失败"
curl -fsS -D "$WORK/s2.h" -o "$WORK/s2.ts" "$SEG_URL" || fail "二次拉取直播分片失败"
cmp -s "$WORK/s1.ts" "$WORK/s2.ts" || fail "直播分片两次内容不一致"
# config/edge.json 里 live.directFromOrigin=true：分片不落盘，两次请求都直连源站。
grep -qi '^x-cache: MISS-DIRECT' "$WORK/s1.h" || fail "直播分片应直连源站（X-Cache: MISS-DIRECT）"
grep -qi '^x-cache: MISS-DIRECT' "$WORK/s2.h" || fail "直播分片第二次仍应直连源站"
hits="$(origin_hits "/live/app/stream/$SEG")"
[[ "$hits" == "2" ]] || fail "直播分片回源 $hits 次，直连模式期望 2 次"
if find "$WORK"/data/live -name '*' -type f 2>/dev/null | grep -q .; then
	fail "直连模式下直播分片不应落盘"
fi
ok "直播分片每次直连源站，不写本地缓存"

step "HTTP DNS：按客户端 IP 就近调度"
bj="$(curl -fsS "http://127.0.0.1:$DNS_PORT/d?dn=cdn.skycast.test&ip=10.1.2.3")"
printf '%s' "$bj" | grep -q '"region": "bj"' || fail "北京 IP 未调度到 bj 区域"
printf '%s' "$bj" | grep -Eq '10\.0\.0\.(11|12)' || fail "北京 IP 未返回北京节点"
ok "10.1.2.3 -> bj 区域节点"

sh="$(curl -fsS "http://127.0.0.1:$DNS_PORT/d?dn=cdn.skycast.test&ip=10.2.2.2")"
printf '%s' "$sh" | grep -q '"region": "sh"' || fail "上海 IP 未调度到 sh 区域"
printf '%s' "$sh" | grep -q '10.0.0.21' || fail "上海 IP 未返回上海节点"
ok "10.2.2.2 -> sh 区域节点"

fallback="$(curl -fsS "http://127.0.0.1:$DNS_PORT/d?dn=cdn.skycast.test&ip=8.8.8.8")"
printf '%s' "$fallback" | grep -q '"region": "bj"' || fail "未知 IP 未回落到 fallbackRegion"
ok "8.8.8.8 -> 回落 bj"

step "运维接口"
status="$(curl -fsS "http://127.0.0.1:$EDGE_PORT/status")"
printf '%s' "$status" | grep -q '"vodHit"' || fail "/status 缺少点播指标"
curl -fsS "http://127.0.0.1:$EDGE_PORT/metrics" | grep -q 'skycast_vod_cache_items' || fail "/metrics 缺少缓存指标"
ok "/status 与 /metrics 正常"

printf '\n\033[32m全部端到端检查通过\033[0m\n'
printf '日志目录: %s\n' "$LOG_DIR"
