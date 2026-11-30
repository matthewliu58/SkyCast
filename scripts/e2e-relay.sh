#!/usr/bin/env bash
# SkyCast 两级拓扑端到端验证：源站 + relay 中间层 + 两个 edge。
# 验证多个 edge 的回源在 relay 层被缓存与合并挡掉，源站只被拉一次。
set -euo pipefail
trap 'printf "\033[31m脚本在第 %s 行意外失败（退出码 %s）\033[0m\n" "$LINENO" "$?" >&2' ERR

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/bin"
LOG_DIR="$ROOT/.e2e"
WORK="$(mktemp -d)"
ORIGIN_PORT="${ORIGIN_PORT:-9000}"
RELAY_PORT="${RELAY_PORT:-8090}"
EDGE1_PORT="${EDGE1_PORT:-8081}"
EDGE2_PORT="${EDGE2_PORT:-8082}"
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
	printf '\n--- relay 日志（尾部） ---\n' >&2
	tail -n 20 "$LOG_DIR/relay.log" >&2 || true
	printf '\n--- edge1 日志（尾部） ---\n' >&2
	tail -n 20 "$LOG_DIR/edge1.log" >&2 || true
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
(cd "$ROOT" && go build -o "$BIN/relay" ./cmd/relay)
(cd "$ROOT" && go build -o "$BIN/edge" ./cmd/edge)
ok "mockorigin / relay / edge 已生成到 bin/"

step "启动组件（源站 -> relay -> edge1/edge2）"
"$BIN/mockorigin" -listen ":$ORIGIN_PORT" -vod "$WORK/vod" -seed 1 -delay 20ms >"$LOG_DIR/origin.log" 2>&1 &
PIDS+=($!)
mkdir -p "$WORK/relay" "$WORK/e1" "$WORK/e2"
(
	cd "$WORK/relay" &&
		exec "$BIN/relay" -config "$ROOT/config/relay.json" \
			-listen ":$RELAY_PORT" -origin "http://127.0.0.1:$ORIGIN_PORT" -node relay-e2e
) >"$LOG_DIR/relay.log" 2>&1 &
PIDS+=($!)
(
	cd "$WORK/e1" &&
		exec "$BIN/edge" -config "$ROOT/config/edge-relay.json" \
			-listen ":$EDGE1_PORT" -origin "http://127.0.0.1:$RELAY_PORT" -node edge-e2e-1
) >"$LOG_DIR/edge1.log" 2>&1 &
PIDS+=($!)
(
	cd "$WORK/e2" &&
		exec "$BIN/edge" -config "$ROOT/config/edge-relay.json" \
			-listen ":$EDGE2_PORT" -origin "http://127.0.0.1:$RELAY_PORT" -node edge-e2e-2
) >"$LOG_DIR/edge2.log" 2>&1 &
PIDS+=($!)

wait_http "http://127.0.0.1:$ORIGIN_PORT/healthz" "源站"
wait_http "http://127.0.0.1:$RELAY_PORT/healthz" "relay 中间层"
wait_http "http://127.0.0.1:$EDGE1_PORT/healthz" "边缘节点 1"
wait_http "http://127.0.0.1:$EDGE2_PORT/healthz" "边缘节点 2"

step "点播：edge1 穿透回源，edge2 在 relay 层命中"
curl -fsS -D "$WORK/h1.h" -o "$WORK/f1.bin" "http://127.0.0.1:$EDGE1_PORT/vod/$VOD_FILE" || fail "edge1 首次点播请求失败"
grep -qi '^x-cache: MISS' "$WORK/h1.h" || fail "edge1 首次请求 X-Cache 应为 MISS"
grep -qi '^x-upstream-cache: MISS' "$WORK/h1.h" || fail "relay 首次也应为 MISS（X-Upstream-Cache）"
grep -qi '^x-upstream-node: relay-e2e' "$WORK/h1.h" || fail "缺少上游节点标识（X-Upstream-Node）"
ok "edge1 MISS -> relay MISS -> 源站"

curl -fsS -D "$WORK/h2.h" -o "$WORK/f2.bin" "http://127.0.0.1:$EDGE2_PORT/vod/$VOD_FILE" || fail "edge2 点播请求失败"
grep -qi '^x-cache: MISS' "$WORK/h2.h" || fail "edge2 本地未缓存，X-Cache 应为 MISS"
grep -qi '^x-upstream-cache: HIT' "$WORK/h2.h" || fail "edge2 应命中 relay 缓存（X-Upstream-Cache: HIT）"
cmp -s "$WORK/f1.bin" "$WORK/f2.bin" || fail "两个边缘响应内容不一致"
ok "edge2 MISS -> relay HIT，内容一致"

hits="$(origin_hits "/vod/$VOD_FILE")"
[[ "$hits" == "1" ]] || fail "源站被访问 $hits 次，期望 1 次（relay 层缓存生效）"
ok "两个边缘拉同一对象，源站只被访问 1 次"

curl -fsS -D "$WORK/h3.h" -o /dev/null "http://127.0.0.1:$EDGE1_PORT/vod/$VOD_FILE" || fail "edge1 二次请求失败"
grep -qi '^x-cache: HIT' "$WORK/h3.h" || fail "edge1 二次请求应命中本地缓存"
ok "edge1 二次请求命中本地磁盘缓存"

step "点播：跨边缘并发同对象，relay 回源合并只拉一次"
curl -fsS -X POST "http://127.0.0.1:$RELAY_PORT/admin/purge?path=/vod/$VOD_FILE" >/dev/null
curl -fsS -X POST "http://127.0.0.1:$EDGE1_PORT/admin/purge?path=/vod/$VOD_FILE" >/dev/null
curl -fsS -X POST "http://127.0.0.1:$EDGE2_PORT/admin/purge?path=/vod/$VOD_FILE" >/dev/null
base="$(origin_hits "/vod/$VOD_FILE")"
CURL_PIDS=()
for i in 1 2 3; do
	curl -fsS -o "$WORK/e1c$i.bin" "http://127.0.0.1:$EDGE1_PORT/vod/$VOD_FILE" &
	CURL_PIDS+=($!)
	curl -fsS -o "$WORK/e2c$i.bin" "http://127.0.0.1:$EDGE2_PORT/vod/$VOD_FILE" &
	CURL_PIDS+=($!)
done
# 只等待这些 curl，不能 wait 全部子进程（会把后台服务一起等）。
for pid in "${CURL_PIDS[@]}"; do
	wait "$pid"
done
for i in 1 2 3; do
	cmp -s "$WORK/f1.bin" "$WORK/e1c$i.bin" || fail "edge1 并发第 $i 个响应内容不一致"
	cmp -s "$WORK/f1.bin" "$WORK/e2c$i.bin" || fail "edge2 并发第 $i 个响应内容不一致"
done
after="$(origin_hits "/vod/$VOD_FILE")"
[[ $((after - base)) -eq 1 ]] || fail "并发期间源站增量 $((after - base)) 次，期望 1 次"
ok "两个边缘共 6 个并发请求，源站只增量回源 1 次"

step "直播：母列表逐层改写，分片在 relay 层缓存"
LIVE_BASE="http://127.0.0.1:$EDGE1_PORT/live/app/stream"
curl -fsS -o "$WORK/master.m3u8" "$LIVE_BASE/index.m3u8" || fail "获取母列表失败"
grep -q '/live/app/stream/chunklist.m3u8' "$WORK/master.m3u8" || fail "母列表未改写到边缘路径"
if grep -q "127.0.0.1:$ORIGIN_PORT" "$WORK/master.m3u8"; then
	fail "母列表仍包含源站地址"
fi
if grep -q "127.0.0.1:$RELAY_PORT" "$WORK/master.m3u8"; then
	fail "母列表仍包含 relay 地址"
fi
ok "母列表中的上游绝对地址已改写为边缘路径"

curl -fsS -o "$WORK/media.m3u8" "$LIVE_BASE/chunklist.m3u8" || fail "获取媒体播放列表失败"
SEG="$(grep -E '^seg-[0-9]+\.ts$' "$WORK/media.m3u8" | tail -1)"
[[ -n "$SEG" ]] || fail "媒体播放列表中没有分片"
ok "媒体播放列表包含分片 $SEG"

curl -fsS -D "$WORK/s1.h" -o "$WORK/s1.ts" "$LIVE_BASE/$SEG" || fail "edge1 拉取直播分片失败"
grep -qi '^x-cache: MISS-DIRECT' "$WORK/s1.h" || fail "边缘直连模式 X-Cache 应为 MISS-DIRECT"
curl -fsS -D "$WORK/s2.h" -o "$WORK/s2.ts" "http://127.0.0.1:$EDGE2_PORT/live/app/stream/$SEG" || fail "edge2 拉取直播分片失败"
grep -qi '^x-upstream-cache: HIT' "$WORK/s2.h" || fail "edge2 的分片请求应命中 relay 缓存"
cmp -s "$WORK/s1.ts" "$WORK/s2.ts" || fail "两个边缘分片内容不一致"
hits="$(origin_hits "/live/app/stream/$SEG")"
[[ "$hits" == "1" ]] || fail "直播分片回源 $hits 次，期望 1 次（relay 分片缓存 + 预取合并）"
ok "两个边缘拉同一分片，源站只被访问 1 次"

step "角色与运维接口"
relay_status="$(curl -fsS "http://127.0.0.1:$RELAY_PORT/status")"
printf '%s' "$relay_status" | grep -q '"role": "relay"' || fail "relay /status 缺少 role=relay"
edge_status="$(curl -fsS "http://127.0.0.1:$EDGE1_PORT/status")"
printf '%s' "$edge_status" | grep -q '"role": "edge"' || fail "edge /status 缺少 role=edge"
curl -fsS "http://127.0.0.1:$RELAY_PORT/metrics" | grep -q 'skycast_relay_requests_total' || fail "relay /metrics 缺少 skycast_relay 指标"
curl -fsS "http://127.0.0.1:$EDGE1_PORT/metrics" | grep -q 'skycast_edge_requests_total' || fail "edge /metrics 缺少 skycast_edge 指标"
ok "角色标识与分层指标正常"

printf '\n\033[32m两级拓扑端到端检查通过\033[0m\n'
printf '日志目录: %s\n' "$LOG_DIR"