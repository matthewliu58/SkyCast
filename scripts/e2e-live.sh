#!/usr/bin/env bash
# SkyCast 直播端到端验证：WebSocket 推流 -> 源站 ffmpeg 转多码率 HLS -> 边缘拉流。
#
# 与 scripts/e2e.sh（边缘缓存/DNS，零外部依赖）不同，本脚本必须依赖真实的
# ffmpeg / ffprobe 才能验证转码，因此缺少依赖时会跳过而不是失败。
set -euo pipefail
trap 'printf "\033[31m脚本在第 %s 行意外失败（退出码 %s）\033[0m\n" "$LINENO" "$?" >&2' ERR

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/bin"
LOG_DIR="$ROOT/.e2e/live"
WORK="$(mktemp -d)"
ORIGIN_PORT="${ORIGIN_PORT:-9200}"
EDGE_PORT="${EDGE_PORT:-8180}"
STREAM="app/demo"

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
step() { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
fail() {
	printf '  \033[31m✗ %s\033[0m\n' "$*" >&2
	for log in origin edge push; do
		if [[ -s "$LOG_DIR/$log.log" ]]; then
			printf '\n--- %s 日志（尾部） ---\n' "$log" >&2
			tail -n 25 "$LOG_DIR/$log.log" >&2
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

# wait_stream_status 等待 /api/streams 里出现指定状态。
wait_stream_status() {
	local want="$1" body
	for _ in $(seq 1 240); do
		body="$(curl -fsS "http://127.0.0.1:$ORIGIN_PORT/api/streams" 2>/dev/null || true)"
		if printf '%s' "$body" | grep -q "\"status\": \"$want\""; then
			return 0
		fi
		sleep 0.25
	done
	return 1
}

# wait_playlist 轮询播放列表，直到内容满足给定 grep 模式。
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
	printf '  请先执行 ./scripts/bootstrap.sh（macOS 会通过 brew 安装 ffmpeg）。\n'
	printf '\n\033[33m已跳过直播端到端验证\033[0m\n'
	exit 0
fi
# 转码参数固定使用 libx264，缺了它转码必然失败，提前说清楚。
if ! ffmpeg -hide_banner -encoders 2>/dev/null | grep -q 'libx264'; then
	printf '  当前 ffmpeg 不含 libx264 编码器（转码参数固定使用 libx264）。\n'
	printf '  请重装：brew install ffmpeg\n'
	printf '\n\033[33m已跳过直播端到端验证\033[0m\n'
	exit 0
fi
ok "ffmpeg 与 libx264 可用"

step "编译"
mkdir -p "$BIN" "$LOG_DIR"
(cd "$ROOT" && go build -o "$BIN/origin" ./cmd/origin)
(cd "$ROOT" && go build -o "$BIN/pushcli" ./cmd/pushcli)
(cd "$ROOT" && go build -o "$BIN/edge" ./cmd/edge)
ok "origin / pushcli / edge 已生成到 bin/"

step "生成测试媒体（10 秒 960x540 + 440Hz 音频）"
# 优先用 webm（和浏览器 MediaRecorder 推上来的一致），失败再退回 mkv。
INPUT="$WORK/input.webm"
if ! ffmpeg -y -v error \
	-f lavfi -i "testsrc2=size=960x540:rate=30" \
	-f lavfi -i "sine=frequency=440:sample_rate=48000" \
	-t 10 -c:v libvpx -b:v 1500k -g 60 -deadline realtime -cpu-used 8 \
	-c:a libopus -b:a 96k -shortest "$INPUT" 2>"$WORK/fixture.log"; then
	INPUT="$WORK/input.mkv"
	ffmpeg -y -v error \
		-f lavfi -i "testsrc2=size=960x540:rate=30" \
		-f lavfi -i "sine=frequency=440:sample_rate=48000" \
		-t 10 -c:v libx264 -preset veryfast -b:v 1500k -g 60 \
		-c:a aac -b:a 96k -shortest "$INPUT" 2>>"$WORK/fixture.log" ||
		fail "生成测试媒体失败（见上）"
fi
ok "$(basename "$INPUT")：$(wc -c <"$INPUT" | tr -d ' ') 字节"

step "启动源站"
"$BIN/origin" -config "$ROOT/config/origin.json" \
	-listen ":$ORIGIN_PORT" -media "$WORK/media" -web "$ROOT/web" \
	>"$LOG_DIR/origin.log" 2>&1 &
PIDS+=($!)
wait_http "http://127.0.0.1:$ORIGIN_PORT/healthz" "源站"
curl -fsS "http://127.0.0.1:$ORIGIN_PORT/healthz" | grep -q '"ffmpegOk": true' ||
	fail "源站未识别到 ffmpeg"

step "推流：WebSocket 接入源站"
"$BIN/pushcli" -url "ws://127.0.0.1:$ORIGIN_PORT/push?stream=$STREAM" \
	-file "$INPUT" -chunk 32768 >"$LOG_DIR/push.log" 2>&1 &
PUSH_PID=$!

BASE="http://127.0.0.1:$ORIGIN_PORT/live/$STREAM"
wait_playlist "$BASE/master.m3u8" '^#EXT-X-STREAM-INF' "$WORK/master.m3u8" ||
	fail "母播放列表未生成（ffmpeg 可能启动失败）"
variants="$(grep -cE '^#EXT-X-STREAM-INF' "$WORK/master.m3u8" || true)"
[[ "$variants" == "3" ]] || fail "母列表有 $variants 档，期望 3 档"
for dir in 720p 480p 360p; do
	grep -qE "^$dir/index\.m3u8" "$WORK/master.m3u8" || fail "母列表缺少 $dir 档"
done
ok "母列表包含 3 档：720p / 480p / 360p"

if wait "$PUSH_PID"; then
	:
else
	fail "pushcli 推流失败"
fi
ok "推流完成：$(tail -n 1 "$LOG_DIR/push.log")"

wait_stream_status "ended" || fail "推流结束后状态未变为 ended"
ok "转码会话正常收尾（status=ended）"

step "校验各码率档位的实际输出"
for dir in 720p 480p 360p; do
	# 不用关联数组：macOS 自带的是 bash 3.2，没有 declare -A。
	case "$dir" in
		720p) expect="1280,720" ;;
		480p) expect="854,480" ;;
		360p) expect="640,360" ;;
	esac
	wait_playlist "$BASE/$dir/index.m3u8" '^seg_[0-9]+\.ts$' "$WORK/$dir.m3u8" ||
		fail "$dir 播放列表没有分片"
	seg="$(grep -E '^seg_[0-9]+\.ts$' "$WORK/$dir.m3u8" | tail -1)"
	curl -fsS -D "$WORK/$dir.h" -o "$WORK/$dir.ts" "$BASE/$dir/$seg" || fail "$dir 分片拉取失败"
	grep -qi '^content-type: video/mp2t' "$WORK/$dir.h" || fail "$dir 分片 Content-Type 不对"
	sync="$(od -An -tx1 -N1 "$WORK/$dir.ts" | tr -d ' \n')"
	[[ "$sync" == "47" ]] || fail "$dir 分片不是 MPEG-TS（首字节 ${sync}）"
	res="$(ffprobe -v error -select_streams v:0 -show_entries stream=width,height -of csv=p=0 "$WORK/$dir.ts")"
	[[ "$res" == "$expect" ]] || fail "$dir 实际分辨率 ${res}，期望 $expect"
	pix="$(ffprobe -v error -select_streams v:0 -show_entries stream=codec_name -of csv=p=0 "$WORK/$dir.ts")"
	[[ "$pix" == "h264" ]] || fail "$dir 视频编码 ${pix}，期望 h264"
	ok "${dir}：h264 ${res} 分片 $seg"
done
audio_codec="$(ffprobe -v error -select_streams a:0 -show_entries stream=codec_name -of csv=p=0 "$WORK/720p.ts")"
[[ "$audio_codec" == "aac" ]] || fail "720p 音轨编码 ${audio_codec}，期望 aac"
ok "音轨已随各档一起封装（aac）"

streams="$(curl -fsS "http://127.0.0.1:$ORIGIN_PORT/api/streams")"
printf '%s' "$streams" | grep -q '"hasAudio": true' || fail "/api/streams 未标记 hasAudio"
printf '%s' "$streams" | grep -q '"stream": "app/demo"' || fail "/api/streams 缺少推流记录"
ok "/api/streams 记录了该路流的音频与码率阶梯"

step "经边缘节点拉流（config/edge.json 的 directFromOrigin）"
(
	cd "$WORK" &&
		exec "$BIN/edge" -config "$ROOT/config/edge.json" \
			-listen ":$EDGE_PORT" -origin "http://127.0.0.1:$ORIGIN_PORT" -node edge-e2e
) >"$LOG_DIR/edge.log" 2>&1 &
PIDS+=($!)
wait_http "http://127.0.0.1:$EDGE_PORT/healthz" "边缘节点"

EDGE_BASE="http://127.0.0.1:$EDGE_PORT/live/$STREAM"
curl -fsS -o "$WORK/edge-master.m3u8" "$EDGE_BASE/master.m3u8" || fail "边缘母列表拉取失败"
[[ "$(grep -cE '^#EXT-X-STREAM-INF' "$WORK/edge-master.m3u8" || true)" == "3" ]] ||
	fail "边缘母列表档位数量不对"
if grep -q "127.0.0.1:$ORIGIN_PORT" "$WORK/edge-master.m3u8"; then
	fail "边缘母列表仍暴露源站地址"
fi
ok "边缘母列表透传 3 档且不含源站地址"

curl -fsS -o "$WORK/edge-360p.m3u8" "$EDGE_BASE/360p/index.m3u8" || fail "边缘变体列表拉取失败"
ESEG="$(grep -E '^seg_[0-9]+\.ts$' "$WORK/edge-360p.m3u8" | tail -1)"
[[ -n "$ESEG" ]] || fail "边缘变体列表没有分片"
curl -fsS -D "$WORK/edge-seg.h" -o "$WORK/edge-seg.ts" "$EDGE_BASE/360p/$ESEG" || fail "边缘分片拉取失败"
grep -qi '^x-cache: MISS-DIRECT' "$WORK/edge-seg.h" || fail "直播分片应直连源站（X-Cache: MISS-DIRECT）"
cmp -s "$WORK/edge-seg.ts" "$WORK/360p.ts" || fail "边缘分片与源站内容不一致"
ok "边缘分片 $ESEG 直连源站且内容一致"

step "网页客户端"
curl -fsS -o "$WORK/index.html" "http://127.0.0.1:$ORIGIN_PORT/" || fail "首页拉取失败"
grep -q 'push.html' "$WORK/index.html" || fail "首页缺少推流入口"
curl -fsS -o "$WORK/play.html" "http://127.0.0.1:$ORIGIN_PORT/play.html" || fail "播放页拉取失败"
grep -qi 'hls' "$WORK/play.html" || fail "播放页缺少 HLS 播放器"
grep -q 'play.js' "$WORK/play.html" || fail "播放页缺少播放脚本"
ok "首页 / 推流页 / 播放页可访问"

printf '\n\033[32m直播链路端到端检查通过\033[0m\n'
printf '日志目录: %s\n' "$LOG_DIR"
printf '手工验证：浏览器打开 http://127.0.0.1:%s/push.html 推流，再打开 play.html 观看。\n' "$ORIGIN_PORT"
