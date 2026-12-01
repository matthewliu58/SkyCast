#!/usr/bin/env bash
# SkyCast 本机全流程演示：五个角色一次拉起，凭流 ID 完成推流/拉流闭环。
#
# 五个角色：
#   1. 推流 server（源站 origin :9100）：WS 接入 + ffmpeg 多码率转码 + HLS 分发
#   2. relay :8090：中间层缓存 + 回源合并
#   3. edge :8081（另附 edge2 :8082 验证 relay 命中）
#   4. 推流客户端 pushcli：按真实码速推测试媒体，源站自动分配唯一流 ID
#   5. 拉流客户端 pullcli：从 /api/streams 发现流 ID，经 edge 拉 HLS 分片
#
# 与 e2e 脚本不同，本脚本验证完成后【保持所有服务运行】，方便用浏览器
# 手动推流 / 观看，Ctrl-C 退出时统一清理。需要 ffmpeg（先跑 ./scripts/bootstrap.sh）。
#
# 拓扑与端口（可用环境变量覆盖）：
#   pushcli/浏览器 ──WS──▶ origin :9100（转码多码率 HLS，分配流 ID）
#                            ▲
#                          relay :8090（缓存 + 回源合并）
#                            ▲
#              edge1 :8081 ──┴── edge2 :8082 ◀── pullcli/浏览器（凭流 ID 拉流）
#
# 用法：
#   ./scripts/demo-relay-live.sh            # 自动推 120s 测试流并保持运行
#   DURATION=300 ./scripts/demo-relay-live.sh
#   STREAM=app/cam ./scripts/demo-relay-live.sh   # 指定流名（省略则源站自动分配流 ID）
set -euo pipefail
trap 'printf "\033[31m脚本在第 %s 行意外失败（退出码 %s）\033[0m\n" "$LINENO" "$?" >&2' ERR

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/bin"
WORK="$ROOT/.demo"
ORIGIN_PORT="${ORIGIN_PORT:-9100}"
RELAY_PORT="${RELAY_PORT:-8090}"
EDGE1_PORT="${EDGE1_PORT:-8081}"
EDGE2_PORT="${EDGE2_PORT:-8082}"
CTL_PORT="${CTL_PORT:-8060}"
DURATION="${DURATION:-120}"
STREAM="${STREAM:-}" # 为空则由源站自动分配唯一流 ID

PIDS=()
cleanup() {
	printf '\n正在停止所有演示进程...\n'
	for pid in "${PIDS[@]:-}"; do
		[[ -n "${pid:-}" ]] && kill "$pid" 2>/dev/null || true
	done
	wait 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM

ok() { printf '  \033[32m✓\033[0m %s\n' "$*"; }
step() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
fail() {
	printf '  \033[31m✗ %s\033[0m\n' "$*" >&2
	for log in origin relay edge1 edge2 push; do
		if [[ -s "$WORK/$log.log" ]]; then
			printf '\n--- %s 日志（尾部） ---\n' "$log" >&2
			tail -n 15 "$WORK/$log.log" >&2
		fi
	done
	exit 1
}

wait_http() {
	local url="$1" name="$2"
	for _ in $(seq 1 100); do
		if curl -fsS "$url" >/dev/null 2>&1; then
			ok "$name 就绪"
			return 0
		fi
		sleep 0.2
	done
	fail "$name 启动失败 ($url)"
}

wait_playlist() {
	local url="$1" pattern="$2" out="$3"
	for _ in $(seq 1 240); do
		if curl -fsS -o "$out" "$url" 2>/dev/null && grep -qE "$pattern" "$out"; then
			return 0
		fi
		sleep 0.25
	done
	return 1
}

step "检查依赖"
missing=()
command -v ffmpeg >/dev/null 2>&1 || missing+=("ffmpeg")
command -v ffprobe >/dev/null 2>&1 || missing+=("ffprobe")
if ((${#missing[@]} > 0)); then
	printf '  缺少依赖：%s\n' "${missing[*]}"
	printf '  请先执行 ./scripts/bootstrap.sh 安装 Go 与 ffmpeg。\n'
	exit 1
fi
ffmpeg -hide_banner -encoders 2>/dev/null | grep -q 'libx264' ||
	fail "ffmpeg 缺少 libx264 编码器，请重装：brew install ffmpeg"
ok "ffmpeg 与 libx264 可用"

step "编译"
mkdir -p "$WORK"
(cd "$ROOT" && go build -o "$BIN/origin" ./cmd/origin)
(cd "$ROOT" && go build -o "$BIN/pushcli" ./cmd/pushcli)
(cd "$ROOT" && go build -o "$BIN/pullcli" ./cmd/pullcli)
(cd "$ROOT" && go build -o "$BIN/relay" ./cmd/relay)
(cd "$ROOT" && go build -o "$BIN/edge" ./cmd/edge)
(cd "$ROOT" && go build -o "$BIN/controller" ./cmd/controller)
ok "origin / pushcli / pullcli / relay / edge / controller 已生成到 bin/"

step "启动控制面 controller :$CTL_PORT（节点注册/心跳/探测上报）"
mkdir -p "$WORK/controller"
"$BIN/controller" -config "$ROOT/config/controller.json" \
	-listen ":$CTL_PORT" -log-dir "$WORK/controller" \
	>"$WORK/controller.log" 2>&1 &
PIDS+=($!)
wait_http "http://127.0.0.1:$CTL_PORT/healthz" "控制面"

step "启动链路：origin :$ORIGIN_PORT <- relay :$RELAY_PORT <- edge1 :$EDGE1_PORT / edge2 :$EDGE2_PORT"
mkdir -p "$WORK/relay" "$WORK/e1" "$WORK/e2"
"$BIN/origin" -config "$ROOT/config/origin.json" \
	-listen ":$ORIGIN_PORT" -media "$WORK/media" -web "$ROOT/web" \
	-controller "http://127.0.0.1:$CTL_PORT" \
	>"$WORK/origin.log" 2>&1 &
PIDS+=($!)
(
	cd "$WORK/relay" &&
		exec "$BIN/relay" -config "$ROOT/config/relay.json" \
			-listen ":$RELAY_PORT" -origin "http://127.0.0.1:$ORIGIN_PORT" -node relay-demo \
			-controller "http://127.0.0.1:$CTL_PORT"
) >"$WORK/relay.log" 2>&1 &
PIDS+=($!)
(
	cd "$WORK/e1" &&
		exec "$BIN/edge" -config "$ROOT/config/edge-relay.json" \
			-listen ":$EDGE1_PORT" -origin "http://127.0.0.1:$RELAY_PORT" -node edge-demo-1 \
			-controller "http://127.0.0.1:$CTL_PORT"
) >"$WORK/edge1.log" 2>&1 &
PIDS+=($!)
(
	cd "$WORK/e2" &&
		exec "$BIN/edge" -config "$ROOT/config/edge-relay.json" \
			-listen ":$EDGE2_PORT" -origin "http://127.0.0.1:$RELAY_PORT" -node edge-demo-2 \
			-controller "http://127.0.0.1:$CTL_PORT"
) >"$WORK/edge2.log" 2>&1 &
PIDS+=($!)

wait_http "http://127.0.0.1:$ORIGIN_PORT/healthz" "源站"
curl -fsS "http://127.0.0.1:$ORIGIN_PORT/healthz" | grep -q '"ffmpegOk": true' ||
	fail "源站未识别到 ffmpeg"
wait_http "http://127.0.0.1:$RELAY_PORT/healthz" "relay 中间层"
wait_http "http://127.0.0.1:$EDGE1_PORT/healthz" "边缘节点 1"
wait_http "http://127.0.0.1:$EDGE2_PORT/healthz" "边缘节点 2"

step "验证节点自动注册与探测上报（控制面视角）"
for _ in $(seq 1 30); do
	NODE_COUNT="$(curl -fsS "http://127.0.0.1:$CTL_PORT/nodes" 2>/dev/null | grep -c '"role"' || true)"
	[[ "$NODE_COUNT" -ge 4 ]] && break
	sleep 1
done
[[ "$NODE_COUNT" -ge 4 ]] || fail "节点未全部注册到控制面（当前 $NODE_COUNT/4）"
ok "4 个节点已自动注册（origin/relay/edge1/edge2）"
for _ in $(seq 1 20); do
	PROBE_COUNT="$(curl -fsS "http://127.0.0.1:$CTL_PORT/probes" 2>/dev/null | grep -o '"count": *[0-9]*' | head -1 | grep -o '[0-9]*' || true)"
	[[ "${PROBE_COUNT:-0}" -ge 4 ]] && break
	sleep 1
done
ok "探测矩阵已上报（${PROBE_COUNT:-0} 条链路结果）：curl http://127.0.0.1:$CTL_PORT/probes"

step "验证拓扑图与最短路径调度（Dijkstra）"
PATH_HOPS="$(curl -fsS "http://127.0.0.1:$CTL_PORT/path?node=edge-demo-1" 2>/dev/null | grep -o '"role"' | wc -l | tr -d ' ' || true)"
[[ "${PATH_HOPS:-0}" -ge 3 ]] || fail "最短路径应含 edge->relay->origin 三跳（当前 ${PATH_HOPS:-0}）"
ok "最短路径已算出（edge-demo-1 -> relay -> origin）：curl http://127.0.0.1:$CTL_PORT/path?node=edge-demo-1"
ok "拓扑图（顶点 + 带权边）：curl http://127.0.0.1:$CTL_PORT/topology"

step "生成测试媒体（${DURATION}s 960x540 + 440Hz 音频）并推流"
INPUT="$WORK/input.webm"
if ! ffmpeg -y -v error \
	-f lavfi -i "testsrc2=size=960x540:rate=30" \
	-f lavfi -i "sine=frequency=440:sample_rate=48000" \
	-t "$DURATION" -c:v libvpx -b:v 1500k -g 60 -deadline realtime -cpu-used 8 \
	-c:a libopus -b:a 96k -shortest "$INPUT" 2>"$WORK/fixture.log"; then
	INPUT="$WORK/input.mkv"
	ffmpeg -y -v error \
		-f lavfi -i "testsrc2=size=960x540:rate=30" \
		-f lavfi -i "sine=frequency=440:sample_rate=48000" \
		-t "$DURATION" -c:v libx264 -preset veryfast -b:v 1500k -g 60 \
		-c:a aac -b:a 96k -shortest "$INPUT" 2>>"$WORK/fixture.log" ||
		fail "生成测试媒体失败"
fi
ok "$(basename "$INPUT")：$(wc -c <"$INPUT" | tr -d ' ') 字节"

# 按真实码速节流推送，让测试流持续 DURATION 秒（而不是几秒内推完）。
SIZE=$(wc -c <"$INPUT" | tr -d ' ')
BPS=$(( SIZE / DURATION ))
DELAY_MS=$(( 32768 * 1000 / BPS ))
PUSH_URL="ws://127.0.0.1:$ORIGIN_PORT/push"
if [[ -n "$STREAM" ]]; then
	PUSH_URL+="?stream=$STREAM"
fi
"$BIN/pushcli" -url "$PUSH_URL" \
	-file "$INPUT" -chunk 32768 -delay "${DELAY_MS}ms" >"$WORK/push.log" 2>&1 &
PIDS+=($!)

# 未指定流名时，从源站流注册表 /api/streams 发现自动分配的流 ID：
# 拉流端不需要预先知道流名，凭注册表里的 ID 拉流。
if [[ -z "$STREAM" ]]; then
	for _ in $(seq 1 100); do
		# 首轮轮询时流可能尚未注册，grep 无匹配会退出 1，|| true 避免 set -e 误杀。
		STREAM="$(curl -fsS "http://127.0.0.1:$ORIGIN_PORT/api/streams" 2>/dev/null |
			grep -o '"id": "[^"]*"' | head -1 | sed 's/.*"\([^"]*\)"$/\1/' || true)"
		[[ -n "$STREAM" ]] && break
		sleep 0.2
	done
	[[ -n "$STREAM" ]] || fail "源站未分配流 ID（见 push.log / origin.log）"
	ok "源站自动分配流 ID: ${STREAM}（已从 /api/streams 发现）"
fi
ok "pushcli 开始推流 ${STREAM}（${DURATION}s，模拟直播）"

step "验证：经 edge1 拉母列表（逐层改写）"
EDGE1_BASE="http://127.0.0.1:$EDGE1_PORT/live/$STREAM"
wait_playlist "$EDGE1_BASE/master.m3u8" '^#EXT-X-STREAM-INF' "$WORK/master.m3u8" ||
	fail "母播放列表未生成（ffmpeg 可能启动失败，见 origin 日志）"
[[ "$(grep -cE '^#EXT-X-STREAM-INF' "$WORK/master.m3u8" || true)" == "3" ]] ||
	fail "母列表档位数量不对"
if grep -qE "127.0.0.1:($ORIGIN_PORT|$RELAY_PORT)" "$WORK/master.m3u8"; then
	fail "母列表仍暴露源站/relay 地址"
fi
ok "edge1 母列表包含 3 档，且只有边缘相对路径"

step "验证：两个边缘拉同一分片，relay 层命中"
wait_playlist "$EDGE1_BASE/360p/index.m3u8" '^seg_[0-9]+\.ts$' "$WORK/360p.m3u8" ||
	fail "360p 播放列表没有分片"
SEG="$(grep -E '^seg_[0-9]+\.ts$' "$WORK/360p.m3u8" | tail -1)"
curl -fsS -D "$WORK/s1.h" -o "$WORK/s1.ts" "$EDGE1_BASE/360p/$SEG" || fail "edge1 分片拉取失败"
curl -fsS -D "$WORK/s2.h" -o "$WORK/s2.ts" "http://127.0.0.1:$EDGE2_PORT/live/$STREAM/360p/$SEG" || fail "edge2 分片拉取失败"
cmp -s "$WORK/s1.ts" "$WORK/s2.ts" || fail "两个边缘分片内容不一致"
grep -qi '^x-upstream-cache: HIT' "$WORK/s2.h" || fail "edge2 的分片请求应命中 relay 缓存"
ok "分片 $SEG 内容一致，edge2 命中 relay 缓存"
printf '\n  edge1 响应头链路：\n'
grep -iE '^(x-cache|x-node|x-upstream-cache|x-upstream-node):' "$WORK/s1.h" | sed 's/^/    /'
printf '  edge2 响应头链路：\n'
grep -iE '^(x-cache|x-node|x-upstream-cache|x-upstream-node):' "$WORK/s2.h" | sed 's/^/    /'

step "验证：全链路日志同请求 ID（落盘 + 入库）"
# 播放列表不缓存、必穿透 edge -> relay -> 源站三层（分片可能命中 relay
# 缓存或预取，命中时不回源，源站没有该 ID 的日志属于正确缓存语义）。
# 重新拉一次母列表，用它的 X-Request-ID 验证三层日志同 ID。
curl -fsS -D "$WORK/m.h" -o "$WORK/m.m3u8" "$EDGE1_BASE/master.m3u8" || fail "母列表拉取失败"
TRACE="$(grep -i '^x-request-id:' "$WORK/m.h" | tr -d '\r' | awk '{print $2}')"
[[ -n "${TRACE}" ]] || fail "edge1 响应缺少 X-Request-ID"
check_logs() {
	local url="$1" name="$2"
	for _ in $(seq 1 30); do
		if curl -fsS "$url/logs?trace=${TRACE}" | grep -Eq '"count": [1-9]'; then
			ok "$name 入库日志包含 trace=${TRACE}"
			return 0
		fi
		sleep 0.2
	done
	fail "$name 日志未入库 trace=${TRACE}"
}
check_logs "http://127.0.0.1:$EDGE1_PORT" "edge1"
check_logs "http://127.0.0.1:$RELAY_PORT" "relay"
check_logs "http://127.0.0.1:$ORIGIN_PORT" "源站"
ok "母列表请求穿透三层，日志同 trace=${TRACE} 落盘并入库（SQLite）"

step "拉流客户端：pullcli 自动发现流 ID，经 edge1 拉流（edge -> relay -> 源站）"
"$BIN/pullcli" -edge "http://127.0.0.1:$EDGE1_PORT" -origin "http://127.0.0.1:$ORIGIN_PORT" \
	-variant 360p -duration 10s -out "$WORK/pull" | tee "$WORK/pull.log"
ok "pullcli 拉流完成，分片已保存到 $WORK/pull/"

printf '\n\033[32m链路验证通过，所有服务保持运行（Ctrl-C 退出并清理）\033[0m\n'
cat <<EOF

浏览器手动体验：
  推流（摄像头/屏幕共享）  http://127.0.0.1:$ORIGIN_PORT/push.html
    流名留空则由源站自动分配流 ID，推流日志里会显示「流ID: ...」。
  流注册表（查流 ID）    curl -s http://127.0.0.1:$ORIGIN_PORT/api/streams
  观看（经 edge1）         http://127.0.0.1:$ORIGIN_PORT/play.html?stream=$STREAM&edge=http://127.0.0.1:$EDGE1_PORT
  观看（经 edge2）         http://127.0.0.1:$ORIGIN_PORT/play.html?stream=$STREAM&edge=http://127.0.0.1:$EDGE2_PORT
    打开后点「经 CDN 边缘」按钮即走 edge -> relay -> 源站链路；「源站直连」作对照。

命令行拉流（凭流 ID，不指定 -stream 则自动发现）：
  $BIN/pullcli -edge http://127.0.0.1:$EDGE1_PORT -origin http://127.0.0.1:$ORIGIN_PORT -duration 30s
  $BIN/pullcli -edge http://127.0.0.1:$EDGE1_PORT -stream $STREAM -variant 720p -out /tmp/skycast-pull

命令行观察：
  curl -sI http://127.0.0.1:$EDGE1_PORT/live/$STREAM/360p/$SEG | grep -i x-
  curl -s http://127.0.0.1:$RELAY_PORT/status    # relay 命中/回源指标
  curl -s http://127.0.0.1:$EDGE1_PORT/status    # edge1 指标
  tail -f $WORK/relay.log                        # 各进程 stdout 日志在 $WORK/*.log
  # 全链路日志反查：拿响应头 X-Request-ID 到任一节点查
  curl -s 'http://127.0.0.1:$EDGE1_PORT/logs?trace=<X-Request-ID>'
  curl -s 'http://127.0.0.1:$RELAY_PORT/logs?trace=<X-Request-ID>'
  curl -s 'http://127.0.0.1:$ORIGIN_PORT/logs?trace=<X-Request-ID>'
  # 落盘文件与 SQLite 库在各节点工作目录：$WORK/{relay,e1,e2}/logs/、源站 ./logs/

自动推流 ${DURATION}s 后结束；之后可随时用浏览器推流页继续推。
EOF

# 保持运行，直到 Ctrl-C。
wait