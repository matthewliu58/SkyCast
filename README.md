# SkyCast

两层 CDN（边缘 access 层 + 可选 relay 中间层）的教学/参考实现，纯 Go 标准库，覆盖：

- **点播（VOD）**：本机硬盘缓存 + 可插拔的**缓存替换系统**（LRU / LFU）、Range 切片、回源合并。
- **直播（Live）**：播放列表实时回源与改写；分片默认**直连上游拉流**（`live.directFromOrigin`），也可切回短 TTL 分片缓存 + 预取。
- **relay 中间层**：多个 edge 向 relay 回源，relay 再向源站回源；回源压力在中间层被缓存与合并挡掉。
- **用户接入 DNS**：自研 **HTTP DNS** 服务 + 基于 **CoreDNS 的 GeoDNS** 配置（由同一份配置生成）。
- **推流源站 + 网页客户端**：浏览器推流（摄像头/屏幕共享）→ WebSocket 接流 → ffmpeg **转成多码率 HLS**（ABR 阶梯）→ 播放页自适应观看。

默认拓扑是边缘直连源站；把 edge 的 `origin` 指向 relay 即切换为两级拓扑，代码完全复用同一套缓存/回源实现。
源站有两个实现：`cmd/origin` 是真实源站（接流 + 转码 + HLS 分发），`cmd/mockorigin` 是零依赖的联调桩。

> 只想把进程拉起来推流/拉流：见 [docs/启动指南.md](docs/启动指南.md)（源站 / relay / edge / 推流端 / 拉流端分步启动与排障）。

## 架构

```
                 ┌──────────── 接入调度 ────────────┐
  播放器 ──DNS──▶ │  HTTP DNS :8053  (自研)          │
                 │  GeoDNS   :53    (CoreDNS + view)│
                 └───────────────┬─────────────────┘
                                 │ 就近节点的 IP
                                 ▼
                 ┌──────────── 边缘 access 层 ───────────┐
                 │  edge :8080（可多个，DNS 就近调度）    │
                 │  ├─ /vod/*  点播：磁盘缓存 + 淘汰       │
                 │  └─ /live/* 直播：播放列表改写 + 分片缓存│
                 │  /status /metrics /admin/purge          │
                 └───────────────┬────────────────────────┘
                                 │ 未命中 / 直播（可选中间层）
                                 ▼
                 ┌──────────── relay 中间层 ────────────┐
                 │  relay :8090                          │
                 │  同一套缓存/回源合并，屏蔽多 edge 回源  │
                 │  直播分片强制短 TTL 缓存 + 预取        │
                 └───────────────┬────────────────────────┘
                                 │ 未命中
                                 ▼
        ┌────────────── 源站层 ──────────────┐
        │  origin :9100  真实源站              │
        │   ├─ /push    WebSocket 接流         │
        │   ├─ /live/*  ffmpeg 多码率 HLS       │
        │   └─ /        网页推流 / 播放页       │
        │  mockorigin :9000  零依赖联调桩       │
        └─────────────────────────────────────┘
```

不启 relay 时 edge 的 `origin` 直接指向源站，就是单层拓扑（`config/edge.json` 默认行为）。

```
cmd/
  edge/        边缘 access 节点（点播 + 直播 + 缓存 + 回源）
  relay/       中间层中继节点（多 edge 回源汇聚，再向源站回源）
  httpdns/     HTTP DNS 调度服务
  origin/      真实源站：推流接入 + 多码率转码 + HLS 分发 + 网页托管
  pushcli/     命令行推流客户端（文件/管道 -> WebSocket，用于联调与 e2e）
  pullcli/     命令行拉流客户端（发现流 ID -> 经 edge 拉 HLS，打印每片命中路径与请求 ID）
  mockorigin/  联调用极简源站（点播文件 + 直播 HLS 模拟 + 回源计数）
  dnsgen/      生成 CoreDNS GeoDNS 配置（Corefile + zones）
internal/
  cache/       磁盘缓存与替换系统（data/meta 分离、LRU/LFU、TTL、原子落盘）
  edge/        HTTP 接入、回源合并、点播填充、直播改写与预取、指标（edge / relay 共用）
  httpdns/     Geo 最长前缀匹配、节点健康探测、加权选点
  dnsgen/      CoreDNS 配置渲染
  ws/          最小 WebSocket（RFC 6455）服务端 + 客户端
  transcode/   ffprobe 音轨探测 + ffmpeg 多码率 HLS 会话
  originsvc/   源站路由：接流、转码编排、HLS 分发、流状态
  config/      配置加载与校验（严格模式，拼错的字段直接报错）
web/           内置网页客户端（推流页 / 播放页 / 首页）
config/        edge.json（边缘直连源站）、edge-relay.json（边缘指向 relay）、relay.json（中间层）、origin.json（源站）、dns.json（DNS 调度，两套 DNS 共用）
deploy/coredns/  dnsgen 生成物（Corefile + zones/*.zone）
scripts/bootstrap.sh    安装/校验 Go、ffmpeg、CoreDNS（幂等）
scripts/e2e.sh          边缘 + DNS 端到端（零外部依赖）
scripts/e2e-relay.sh    源站 + relay + 双 edge 两级拓扑端到端（零外部依赖）
scripts/demo-relay-live.sh  本机全流程演示：五角色（源站/relay/edge/推流端/拉流端）凭流 ID 闭环，保持运行供浏览器体验
scripts/e2e-live.sh     推流 + 转码 + 拉流端到端（需要 ffmpeg）
```

## 快速开始

```bash
# 0) 一次性初始化：Go >= 1.24 + ffmpeg(含 libx264) + CoreDNS（可选）
#    幂等，已有就只校验；加 --check 只检查不安装
./scripts/bootstrap.sh

make build

# 1) 边缘联调用的源站桩（自动生成一个 1MB 示例点播文件）
./bin/mockorigin -listen :9000 -seed 1

# 2) 边缘节点
./bin/edge -config config/edge.json -listen :8080 -origin http://127.0.0.1:9000

# 3) HTTP DNS
./bin/httpdns -config config/dns.json -listen :8053
```

点播：

```bash
curl -I http://127.0.0.1:8080/vod/sample-1mb.mp4   # X-Cache: MISS  (首次回源)
curl -I http://127.0.0.1:8080/vod/sample-1mb.mp4   # X-Cache: HIT   (命中磁盘缓存)
curl -r 1024-2047 http://127.0.0.1:8080/vod/sample-1mb.mp4 -o part.bin  # 206
```

直播（HLS）：

```bash
curl -s http://127.0.0.1:8080/live/app/stream/index.m3u8     # 母列表：源站绝对地址已改写为边缘路径
curl -s http://127.0.0.1:8080/live/app/stream/chunklist.m3u8 # 媒体列表：滚动窗口
curl -sI http://127.0.0.1:8080/live/app/stream/seg-0.ts      # X-Cache: MISS-DIRECT（直连源站）
```

真实源站 + 网页推流（需要 ffmpeg，见 [推流与转码](#推流网页推流--多码率转码源站)）：

```bash
make run-origin        # 源站 :9100（WebSocket 接流 + 转码 + HLS + 网页）
# 浏览器打开 http://127.0.0.1:9100/push.html  推流（摄像头 / 屏幕共享）
# 浏览器打开 http://127.0.0.1:9100/play.html?stream=app/demo  观看（自动切档）
```

DNS 调度：

```bash
curl -s 'http://127.0.0.1:8053/d?dn=cdn.skycast.test&ip=10.1.2.3'  # -> bj 区域节点
curl -s 'http://127.0.0.1:8053/d?dn=cdn.skycast.test&ip=10.2.2.2'  # -> sh 区域节点
curl -s 'http://127.0.0.1:8053/nodes'                              # 节点健康状态
```

一键验证（起三个进程 + 断言缓存命中/回源次数/Range/改写/DNS 调度）：

```bash
make e2e                # 默认端口 9000/8080/8053
EDGE_PORT=18080 ORIGIN_PORT=19000 DNS_PORT=18053 make e2e   # 端口被占用时
make e2e-relay          # 源站 + relay + 双 edge 两级拓扑（默认端口 9000/8090/8081/8082）
make e2e-live           # 推流 -> 转码 -> 边缘拉流（需要 ffmpeg，缺失时自动跳过）
```

## 点播：缓存与替换系统

**请求路径**（`internal/edge/vod.go`）

| 场景 | 行为 |
| --- | --- |
| 命中 | `http.ServeContent` 直接从磁盘返回，天然支持 Range / If-Range / If-None-Match / HEAD |
| 未命中，普通 GET | 同 key 回源合并：leader 边收边发给客户端，同时写临时文件；EOF 后原子 `rename` 入缓存 |
| 未命中，带 Range | 先完整填充再按 Range 切片，保证 206 语义正确；超出容量/失败则退化为直连回源 |
| 客户端中途断开 | 放弃本次填充并删除临时文件，**不会把半截对象写进缓存** |
| 对象大于缓存容量 | 正常返回给客户端，但不落盘（避免写爆磁盘），下次仍回源 |
| 源站 4xx/5xx | 原样透传，不缓存 |

并发同一个 key 时只有一个请求回源，其余请求等填充完成后直接读盘（`internal/edge/flight.go`）。

**存储布局**（`internal/cache`）

```
<dir>/data/<hh>/<sha1>              对象数据
<dir>/meta/<hh>/<sha1>.meta         对象元数据（JSON：key/size/etag/时间戳/TTL）
<dir>/tmp/<sha1>.<pid>.<ts>.part    回源写入中的临时文件
```

- 索引常驻内存，启动时扫描 meta 目录重建；数据文件缺失、大小不一致、已过期的条目会被自动丢弃并清理。
- 容量超限时按策略淘汰；`maxBytes` 同时是**单个对象**的上限。
- TTL 到期由后台 janitor 周期清理，`Open` 也会惰性判定过期。
- 淘汰策略（`NewPolicy`）：`lru`（默认，双向链表）与 `lfu`（O(1) 频次桶，**同频次内按 LRU** 排序以缓解缓存污染）。

```bash
./bin/edge -config config/edge.json -policy lfu   # 切换为 LFU
```

**并发与一致性要点**（已用 `-race` 覆盖）

- 索引与容量计数由 `Store.mu` 保护；读请求在持锁期间完成 `os.Open`，所以淘汰不会让已打开的读失败。
- 写入先落 `tmp`，`rename` 后再登记索引；元数据临时文件名唯一，同一 key 并发覆盖写不会互相删数据。
- 同 key 覆盖时保留磁盘文件（新数据已落在同一路径）。

## 直播：回源与改写

- 播放列表**不缓存**（`no-store`），每次回源并改写：指向源站的绝对地址 → 边缘路径；相对地址保持原样（客户端以边缘地址为基准解析，仍落在本节点）。`#` 标签与第三方域名地址不改。
- 分片有两种模式，由 `live.directFromOrigin` 控制：
  - **直连源站**（默认，`true`）：每个分片请求都回源拉流后转发，边缘不落盘、不预取。`X-Cache: MISS-DIRECT`。
  - **短 TTL 缓存**（`false`）：分片按 `live.segmentTTL`（默认 30s）落盘，过期即重新回源；返回播放列表后异步预取最新 N 个分片（`live.prefetch`），预取与客户端请求共享回源合并。
- 两种模式下客户端都只面向边缘地址，源站地址不会暴露给播放器。
- 直播与点播使用两套独立缓存目录与容量，互不挤占。

## relay 中间层：多边缘回源汇聚

edge 与 relay 共用 `internal/edge` 同一套实现（缓存、回源合并、播单改写、预取），由配置 `role` 区分：

- **edge**（默认）：面向播放器，上游可以是源站或 relay。
- **relay**：面向多个 edge，上游是源站。同 key 回源合并在这个层把多个 edge 的并发请求收敛成一次回源；点播/直播分片都落盘缓存。**不允许 `live.directFromOrigin=true`**（中间层不缓存就失去了屏蔽源站的意义，配置校验直接报错）。

两级拓扑下的典型行为：

| 场景 | 链路 |
| --- | --- |
| 点播，两个 edge 先后拉同一对象 | edge1 MISS → relay MISS → 源站；edge2 MISS → relay HIT，源站只被拉 1 次 |
| 点播，多 edge 并发拉同一对象 | 各 edge 内部先合并，relay 再合并，源站只被拉 1 次 |
| 直播分片（edge 直连模式） | 每个分片请求都到 relay，relay 短 TTL 缓存 + 预取，源站每分片只被拉 1 次 |
| 直播播单 | 逐层回源逐层改写，播放器看到的始终只有边缘地址 |

启动方式（配合 `make run-origin` 或 mockorigin）：

```bash
make run-relay          # relay :8090，上游 http://127.0.0.1:9000
make run-edge-relay     # edge :8080，上游指向 relay :8090
# 多边缘：同一份 edge-relay.json，不同 -listen/-node 即可
./bin/edge -config config/edge-relay.json -listen :8081 -node edge-bj-2
```

链路排查：响应头 `X-Upstream-Cache` / `X-Upstream-Node` 透传上游的缓存状态与节点名，
配合本层 `X-Cache` / `X-Node` 可以直接看出每一层的命中情况；relay 的 `/metrics` 使用 `skycast_relay_*` 前缀，与边缘的 `skycast_edge_*` 区分。

### 本机全流程演示（五角色凭流 ID 闭环）

```bash
./scripts/bootstrap.sh          # 首次：安装 Go / ffmpeg（幂等）
make demo-relay                 # 或 ./scripts/demo-relay-live.sh
```

脚本一次拉起五个角色：

| 角色 | 进程 | 职责 |
| --- | --- | --- |
| 推流 server（源站） | origin :9100 | WS 接流 + ffmpeg 多码率转码 + HLS 分发，**自动分配唯一流 ID** |
| 中间层 | relay :8090 | 缓存 + 回源合并 |
| 边缘 | edge1 :8081 / edge2 :8082 | 拉流入口，逐层改写播放列表 |
| 推流客户端 | pushcli | 按真实码速推 120s 测试媒体（`DURATION=300` 可调） |
| 拉流客户端 | pullcli | 从 `/api/streams` 发现流 ID，经 edge1 拉 HLS 分片并落盘 |

流 ID 是拉流的唯一凭证：推流不带 `stream` 参数时源站分配 `app/live-<随机8位>`，通过 WS 告知推流端并登记到流注册表 `/api/streams`（`id` 字段）；拉流端不需要预先知道流名，查注册表或直接让 pullcli 自动发现。脚本依次验证：两个边缘拉同一分片时 relay 层命中、全链路日志同请求 ID 落盘入库、pullcli 经 edge -> relay -> 源站拉到分片，然后**保持运行**：

- 浏览器推流（摄像头/屏幕）：`http://127.0.0.1:9100/push.html`，流名留空即自动分配流 ID，日志里会显示「流ID: ...」
- 经边缘观看：`http://127.0.0.1:9100/play.html?stream=<流ID>&edge=http://127.0.0.1:8081`，点「经 CDN 边缘」按钮；`edge` 参数可换成 8082 对比两个边缘
- 命令行拉流：`./bin/pullcli -edge http://127.0.0.1:8081 -origin http://127.0.0.1:9100 -duration 30s`（不指定 `-stream` 则自动发现；`-variant 720p` 选档，`-out <目录>` 保存分片）
- 节点响应带 CORS 头，hls.js 跨端口拉流不会被浏览器拦截；Ctrl-C 退出时统一清理进程

## 日志系统：落盘 + 入库 + 全链路请求 ID

各服务启动时统一初始化日志（`internal/logging`），一条日志同时走三路：

1. **stdout**：保持原有控制台输出；
2. **落盘文件**：默认 `./logs/<服务名>.log`，按大小轮转（默认 32MB，保留 3 个备份）；
3. **SQLite 入库**：默认 `./logs/<服务名>.db`（纯 Go 驱动 modernc.org/sqlite，无 cgo），异步批量写入不阻塞请求，默认保留 7 天。

每条日志带一个**随机生成的 16 位十六进制 id**；同一次调用在 edge → relay → 源站上的所有日志还共享一个**链路 ID（trace）**：

- 入口节点从请求头 `X-Request-ID` 取链路 ID，缺失时随机生成，并在响应头带回；
- 回源时逐层透传该头，上游沿用同一 ID，因此拿任意一个响应头的 `X-Request-ID` 就能反查三层日志；
- 推流是长连接会话，源站另生成随机会话 ID，会话内接入/探测/转码/收尾日志同 ID，并通过 WebSocket 告知推流端、在 `/api/streams` 的 `trace` 字段暴露；
- 命中缓存/预取时请求不会到达上游，上游没有该 ID 的日志属于正确缓存语义（播放列表不缓存，必穿透三层）。

```bash
# 拿响应头里的 X-Request-ID 到任一节点反查
curl -sI http://127.0.0.1:8081/live/app/demo/master.m3u8 | grep -i x-request-id
curl -s 'http://127.0.0.1:8081/logs?trace=<ID>'   # edge
curl -s 'http://127.0.0.1:8090/logs?trace=<ID>'   # relay
curl -s 'http://127.0.0.1:9100/logs?trace=<ID>'   # 源站
# 也可以直接查 SQLite 库
sqlite3 logs/edge.db "SELECT ts,level,msg,attrs FROM logs WHERE trace='<ID>'"
```

配置项（edge / relay / origin 通用，`log` 段）：`level`、`dir`、`file`、`maxBytes`、`backups`、`dbPath`、`dbMaxAge`（秒）；旧的 `logLevel` 字段仍兼容。命令行 `-log-dir` 可整体覆盖日志目录（同机多实例各自独立落盘/入库）。`file` 或 `dbPath` 置空可分别关闭落盘/入库。

## 推流：网页推流 + 多码率转码（源站）

真实源站在 `cmd/origin`（`internal/originsvc`），一个进程同时负责：WebSocket 接流、ffmpeg 多码率转码、HLS 分发、网页托管。它同样只用 Go 标准库，ffmpeg/ffprobe 作为外部进程运行（运行期依赖，由 `./scripts/bootstrap.sh` 安装）。

### 推流链路

```
浏览器 MediaRecorder(webm)
   └─ WebSocket 二进制帧 ──▶ /push?stream=app/name
                                 │ 1) 先缓冲 128KB / 2.5s 样本
                                 │ 2) ffprobe 判断有没有音轨
                                 │ 3) ffmpeg: split -> 3 档 scale+pad -> libx264
                                 ▼
                          <mediaDir>/app/name/
                              master.m3u8          母列表（3 档）
                              720p/index.m3u8 + seg_00001.ts
                              480p/...   360p/...
                                 │
                                 ▼
                          GET /live/app/name/master.m3u8
```

- 推流协议就是 WebSocket 二进制帧，帧内容直接是容器字节流（webm / mkv / mp4 都行）；文本帧当控制消息忽略；连接关闭即结束这路流。
- **流 ID**：`stream` 参数可省略，源站自动分配 `app/live-<随机8位>` 并通过 WS 文本帧「流ID: ...」告知推流端；拉流端凭 `/api/streams` 里的 `id` 拉流（`/live/<流ID>/master.m3u8`）。
- 流名只允许 `[A-Za-z0-9][A-Za-z0-9_-]{0,63}`，可写 `name` 或 `app/name`，不允许 `.` 与额外 `/`，从根上堵住路径穿越。
- 同一流名重复推流会踢掉旧会话；并发路数超过 `maxStreams` 直接拒绝并回一条文本消息。

### 转码（为什么必须外包给 ffmpeg）

Go 生态没有可用于生产的 H.264 编码器，而 ABR 需要每档独立编码一份，所以 `internal/transcode` 只做参数编排与进程管理，编码本身交给 ffmpeg：

| 参数 | 作用 |
| --- | --- |
| `-filter_complex "[0:v]split=3;[s0]scale=...[v0];..."` | 一次解码、三次缩放，每档 `scale+pad+setsar=1` 固定输出分辨率与像素宽高比（不依赖源分辨率） |
| 每档 `-map [vi] -c:v:i libx264 -b:v:i/-maxrate:i/-bufsize:i` | 每档独立码率约束（默认 720p 1800k / 480p 900k / 360p 450k）；参数带输出流选择器 `:v:i`，兼容 ffmpeg 9.x（不带选择器会被视为全局选项互相覆盖） |
| `-force_key_frames expr:gte(t,n_forced*2)` + `-g 30*seg` | GOP 与分片长度对齐，每片开头都是关键帧，播放器才能独立起播与切档 |
| `-filter_complex "...;[0:a]asplit=3[a0][a1][a2]"` + `-var_stream_map "v:0,a:0,name:720p v:1,a:1,..."` | 音频也拆成每档一路独立编码；ffmpeg 9.x 的 HLS muxer 不允许同一条基本流出现在多个 variant（旧写法共享 a:0 会报错） |
| `-master_pl_name master.m3u8` + `-hls_segment_filename %v/seg_%05d.ts` | 生成母列表，每档分片落到自己的目录 |
| `-hls_flags delete_segments+independent_segments+temp_file` | 滚动删除旧分片、标记独立分片、先写临时文件避免读到半个分片 |
| `-hls_delete_threshold` | 比 `hls_list_size` 多留几个分片，降低边缘回源 404 |

音频是**先探测再决定**：推流开始先缓冲一小段，用 `ffprobe -show_entries stream=codec_type` 判断有没有音轨。没有音轨（例如拒绝麦克风权限）就退化成纯视频 HLS，`var_stream_map` 不带 `a:0`，不会因为 `-map 0:a:0` 失败把整路推流拖死。

### 网页客户端（`web/`）

- `push.html` / `push.js`：摄像头走 `getUserMedia`，屏幕共享走 `getDisplayMedia`；`MediaRecorder` 每 500ms 切一块，转 `ArrayBuffer` 经 WebSocket 发出；`bufferedAmount` 超过 4MB 时丢帧（宁可掉质量也不让延迟无限累积）；麦克风不可用时自动回退纯视频；流名留空时由源站自动分配流 ID 并回填输入框。
- `play.html` / `play.js`：Safari 用原生 HLS；其他浏览器动态加载 hls.js，监听 `LEVEL_SWITCHED` 显示当前码率，码率芯片可手动锁定档位；默认 `liveSyncDurationCount: 3`。
- `index.html`：推流/观看入口 + 当前在线流列表（来自 `/api/streams`）。

### 源站接口

| 接口 | 说明 |
| --- | --- |
| `WS /push?stream=app/name` | 推流接入；省略 `stream` 则自动分配唯一流 ID，WS 回「流ID」与「会话ID」 |
| `GET /live/<app>/<name>/master.m3u8` | 母列表（多码率） |
| `GET /live/<app>/<name>/<variant>/index.m3u8` | 单档播放列表 |
| `GET /live/<app>/<name>/<variant>/seg_%05d.ts` | 分片（支持 Range；只放行 `.m3u8` / `.ts`，双重路径穿越防护） |
| `GET /api/streams` | 流注册表：`id`（流 ID，拉流凭证）、`starting/live/ended/failed`、有无音轨、已收字节、码率阶梯、`trace`（推流会话 ID） |
| `GET /healthz` | 健康检查（含 `ffmpegOk`） |
| `GET /` | 网页客户端 |

把边缘的 `-origin` 指向这个源站就能验证完整链路（边缘只做改写与转发）：

```bash
./bin/origin -config config/origin.json -listen :9100 &
./bin/edge -config config/edge.json -listen :8080 -origin http://127.0.0.1:9100
```

`make e2e-live` 会自动跑一遍：ffmpeg 合成 10s 测试源 → `pushcli` 推流 → 断言母列表 3 档、每档分辨率/h264/aac 正确 → 经边缘拉分片并校验 `X-Cache: MISS-DIRECT`。缺少 ffmpeg 时脚本只提示并跳过。

## DNS 接入

### 1) HTTP DNS（自研，`internal/httpdns`）

调度算法：**Geo（最长前缀 CIDR 匹配）→ 区域过滤 → 健康过滤 → 权重随机**。

- 客户端 IP：显式 `ip` 参数 > `X-Forwarded-For` 首段 > TCP 对端。
- 区域未识别时用 `fallbackRegion`；域名配置了 `regions` 时校正到允许区域。
- 同区域全不健康 → 跨区域兜底；全集群不健康 → 降级返回全部节点（避免整体无应答）。
- TTL：请求参数 > 域名配置 > 全局默认，夹在 `[1, maxTTL]`。
- 后台按 `health.interval` 探测 `healthUrl`，连续失败 `unhealthyAfter` 次判定不健康（同时读取 `inflight` 便于排障）。

接口：

| 接口 | 说明 |
| --- | --- |
| `GET /d?dn=<域名>&ip=<客户端IP>&ttl=<秒>` | 简版应答，字段兼容 DNSPod HTTPDNS（`dns`/`client_ip`），并附加 `node`/`region` |
| `GET /resolve?name=<域名>` | 返回调度详情（区域、是否命中、策略、候选） |
| `GET /nodes` | 节点健康快照 |
| `GET /healthz` | 健康检查 |

### 2) GeoDNS（CoreDNS，`deploy/coredns`）

`config/dns.json` 同时驱动两种接入方式，避免两套配置漂移：

```bash
go run ./cmd/dnsgen -config config/dns.json -out deploy/coredns
# 生成 deploy/coredns/Corefile 与 deploy/coredns/zones/*.zone
coredns -conf deploy/coredns/Corefile
```

生成的 Corefile 用 `view` 插件按 `incidr(client_ip(), ...)` 选择区域 zone，每个 zone 只包含该区域的节点 A 记录，最后一个 `view default { expr true }` 兜底。

注意 CoreDNS 的 `view` 块里只能放 `expr`，`file` 等指令必须留在 server 块层级，所以**每个区域对应一个同 zone 的独立 server 块**：

```
skycast.test:53 {
    bind 0.0.0.0
    errors
    log
    cache 30
    reload 30s

    # 运维端点只需声明一次（health 会真实监听端口）
    health :8081
    ready :8181
    prometheus :9153

    # 区域 bj
    view bj {
        expr incidr(client_ip(), '127.0.0.0/8') || incidr(client_ip(), '10.1.0.0/16')
    }
    file zones/skycast.test.bj.zone
}

skycast.test:53 {
    ...
    # 兜底：未命中任何网段的客户端
    view default {
        expr true
    }
    file zones/skycast.test.default.zone
}
```

验证（端口写死在 server 块里，本机非 root 测试时先把 `skycast.test:53` 改成 `skycast.test:1053` 再启动）：

```bash
dig @127.0.0.1 -p 1053 cdn.skycast.test +short      # 本机网段 -> bj 节点
dig @127.0.0.1 -p 1053 live.skycast.test +noall +answer   # 域名级 TTL 生效
dig @127.0.0.1 -p 1053 grpc.skycast.test +short     # NXDOMAIN
```

如需精确到城市/运营商，可加 `geoip` 插件并把 `view` 的 `expr` 换成 `metadata('geoip/city/name')`（生成器里留有示例注释）。

## 控制面：controller（节点注册与上游路径下发）

与 HTTPDNS 的分工：HTTPDNS 面向**客户端**（决定去哪个 edge）；controller（`internal/controller`，默认 :8060）面向**节点**——edge/relay 来问“我的上游去哪”，返回 `IP:port` 格式的路径列表。

```bash
make run-controller   # 或 ./bin/controller -config config/controller.json

# 节点注册（兼首次心跳）
curl -X POST :8060/register -d '{"role":"origin","node":"origin","addr":"127.0.0.1:9100"}'
curl -X POST :8060/register -d '{"role":"relay","node":"relay-demo","addr":"127.0.0.1:8090"}'
curl -X POST :8060/register -d '{"role":"edge","node":"edge-demo-1","addr":"127.0.0.1:8081"}'

# edge 问上游 -> relay 列表；relay 问上游 -> 源站列表
curl ':8060/route?role=edge'    # {"upstreams":["127.0.0.1:8090"],...}
curl ':8060/route?role=relay'   # {"upstreams":["127.0.0.1:9100"],...}

curl -X POST :8060/heartbeat -d '{"node":"edge-demo-1"}'   # 周期续约
curl -X POST :8060/unregister -d '{"node":"edge-demo-1"}'  # 优雅下线
curl :8060/nodes    # 注册表与健康状态
```

规则：心跳超时（`heartbeatTTL`，默认 30s）的节点自动从路径中摘除，续约后恢复；多个健康上游时按轮转排序返回，分摊负载；每个请求带 `X-Request-ID`，事件入库可查 `/logs`。

### 节点自动接入：注册 / 心跳 / 探测上报（`internal/nodeagent`）

edge/relay/origin 配置 `"controller": "http://127.0.0.1:8060"`（或 `-controller` 参数）后，启动即自动：

1. **注册**：上报 role/node/addr（IP:port），失败周期重试，控制面重启后自动重新注册
2. **心跳 + 指标上报**：每 10s 采集进程 CPU/内存、goroutine 数、主机内存总量（darwin sysctl / linux /proc），随 `POST /report` 上报
3. **探测任务**：`GET /tasks?node=名` 领取任务——探测上游角色全部健康节点 + 同角色对等节点（edge→relay+其他edge，relay→源站+其他relay），逐个 HTTP `/healthz` 探测并把连通性/时延随上报提交

控制面新增接口：

```bash
curl :8060/tasks?node=edge-demo-1   # 探测任务下发 {tasks:[{target,url}],interval}
curl :8060/probes                   # 最新探测矩阵：谁探了谁、通不通、时延
curl :8060/nodes                    # 注册表（含每节点最新 metrics）
```

`make demo-relay` 会先启动 controller 再拉节点，并验证 4 节点自动注册与探测矩阵上报。

### 拓扑图与最短路径调度（`internal/controller/topology.go`）

控制面把注册表、探测矩阵、指标三份数据合成一张**加权有向图**，再用 **Dijkstra 最短路径**做回源选路。数据闭环：

```
节点 agent ─注册/心跳─▶ 注册表（role/node/addr/健康）
节点 agent ─探测结果─▶ 探测矩阵（from→target 连通性/时延）   ─▶ 拓扑图 ─▶ Dijkstra ─▶ /path、/route
节点 agent ─CPU/内存─▶ 节点指标（负载惩罚）
```

**建图规则**（每次查询时实时构建，无缓存过期问题）：

- **顶点** = 心跳 TTL 内的健康注册节点；超时节点连同其关联边一起消失
- **实测边** = 上报的成功探测（`ok=true`），方向 from→target；探测失败不建边（链路视为不可用）
- **合成边（兜底）** = 某节点对上游角色没有任何成功探测时，按 `edge→relay→origin` 层级补边，保证刚启动、探测数据未就绪时路径依然可达
- **边权** = `max(实测时延ms, 0.1) + 目标节点 CPU%`；合成边基础权 50ms 当量（未验证链路代价高于任何实测低时延链路）。每 1% CPU 折算 1ms，让高负载节点即使时延低也会被绕行

**调度算法**：以请求节点为源点跑 Dijkstra（标准库 `container/heap`），终点为**全程代价最小的健康 origin**；同角色对等边（edge→edge、relay→relay）也在图中，因此支持多跳中转路径，不限于固定三级。

```bash
curl :8060/topology                 # 拓扑图：顶点（含指标）+ 带权边（probed 区分实测/合成）
curl ':8060/path?node=edge-demo-1'  # 到最近源站的最短路径
curl ':8060/route?role=edge&node=edge-demo-1'  # 上游列表按“经由该上游到源站的全程代价”排序
```

真实运行输出（本机临时栈实测）：

```json
// GET /path?node=edge-t1 —— 三跳路径，代价 = 两段边权之和
{"algorithm":"dijkstra","from":"edge-t1","to":"origin","cost":1.22,
 "hops":[{"node":"edge-t1","role":"edge","addr":"127.0.0.1:18081"},
         {"node":"relay-t","role":"relay","addr":"127.0.0.1:18090"},
         {"node":"origin","role":"origin","addr":"127.0.0.1:19000"}]}

// GET /route?role=edge&node=edge-t1 —— algo 标记调度算法
{"role":"edge","upstreamRole":"relay","upstreams":["127.0.0.1:18090"],
 "count":1,"algo":"shortest-path","ttl":30}
```

降级规则：`/route` 不带 `node` 参数（或拓扑不可用）时退回轮转（`algo:"round-robin"`），行为与旧版一致；没有可达源站时 `/path` 返回 404。单测覆盖：边权含 CPU 惩罚、低时延链路优先、高负载绕行、无探测兜底、不可达 404。

数据面现状：edge/relay 回源仍用静态配置的上游地址；控制面的 `/route?node=` + `/path` 已具备动态选父能力，节点侧接入只需把静态 upstream 换成周期拉取的结果。

## 配置

`config/edge.json`（edge-relay.json / relay.json 字段相同，只是默认值与上游指向不同）

| 字段 | 说明 |
| --- | --- |
| `role` | 节点角色：`edge`（默认）或 `relay`；relay 默认监听 :8090、缓存目录 `./data/relay/*`，且禁止直播直连模式 |
| `listen` / `node` | 监听地址与节点名（会写入 `X-Node`、状态页） |
| `origin` / `origins` | 上游地址（源站或 relay）；多个上游时按顺序做故障转移（5xx 与连接失败切换） |
| `originTimeout` | 回源响应头超时（不影响大文件传输时长） |
| `fillWait` | 跟随者等待首个请求填充的最长时间，超时直连回源 |
| `cache.dir` / `cache.maxBytes` / `cache.policy` | 点播缓存目录、容量上限（也是单对象上限）、淘汰策略 |
| `cache.sweepEvery` | 过期对象清理间隔 |
| `cache.liveDir` / `cache.liveMaxBytes` | 直播分片缓存目录与容量 |
| `live.directFromOrigin` | 直播分片是否直连上游（true：不落盘；false：短 TTL 分片缓存；relay 角色禁止 true） |
| `live.segmentTTL` | 直播分片缓存存活时间（仅 `directFromOrigin=false` 时生效） |
| `live.prefetch` | 播放列表返回后预取的分片数，0 关闭 |
| `live.maxPlaylistBytes` | 播放列表体积上限（防止异常大文件打爆内存） |

`config/origin.json`

| 字段 | 说明 |
| --- | --- |
| `listen` | HTTP 监听地址，推流 / HLS / 网页共用一个端口 |
| `mediaDir` | HLS 输出根目录（`<mediaDir>/<app>/<name>/<variant>/`） |
| `webDir` | 网页客户端目录 |
| `app` | 推流名省略 app 时使用的默认应用名 |
| `ffmpeg` / `ffprobe` | 外部可执行文件路径 |
| `segmentSeconds` | 分片时长（1~10 秒） |
| `playlistSize` | 播放列表保留分片数（至少 3） |
| `maxStreams` | 并发推流上限 |
| `probeTimeout` | 音轨探测样本的最长等待时间 |
| `ladder[]` | 码率阶梯：`name/width/height/videoBitrate/maxRate/bufSize/audioBitrate` |

`config/dns.json`

| 字段 | 说明 |
| --- | --- |
| `zone` | 调度域名后缀 |
| `ttl` / `maxTTL` / `maxAnswers` | 默认 TTL、TTL 上限、单次返回 IP 数 |
| `fallbackRegion` | 无法识别客户端归属时的区域 |
| `regions[].cidrs` | 区域对应的客户端网段（最长前缀优先） |
| `nodes[]` | 节点：`name/ip/region/isp/weight/healthUrl` |
| `domains[]` | 业务域名及其允许区域、域名级 TTL |
| `health` | 探测间隔、超时、判定阈值 |

## 观测

- `GET /status`：角色（`role`）、请求数、点播命中率、回源字节、两块缓存的容量/条目/淘汰数、同 key 回源中的数量。
- `GET /metrics`：Prometheus 文本格式（边缘 `skycast_edge_*`、relay `skycast_relay_*`，另有 `skycast_vod_cache_*`、`skycast_live_cache_*`）。
- `POST /admin/purge?path=/vod/xxx`：手动清理单个缓存对象（内容下线/纠错用；两级拓扑下需逐层 purge）。
- 响应头 `X-Cache`：`HIT` / `HIT-AFTER-FILL` / `MISS` / `MISS-TO-ORIGIN` / `MISS-PLAYLIST` / `BYPASS-*`，便于排查走了哪条路径。
- 响应头 `X-Upstream-Cache` / `X-Upstream-Node`：上游（relay 或源站）的缓存状态与节点名，两级拓扑下逐层定位命中情况。

## 明确没做的部分

按"两层、只要 access + relay"的范围，以下刻意留空：鉴权与防盗链（URL 签名）、更多级缓存、回源带宽/并发限流、QUIC/HTTP3、分片级预热与淘汰策略下沉、地域化日志与计费。控制面已具备注册/心跳/指标/探测矩阵/拓扑图/最短路径调度，节点已自动接入；但数据面回源仍用静态配置，尚未把 `/route?node=` 的结果接进实际回源请求。缓存键目前只用路径（忽略 query），接入带签名的 URL 前需要先决定签名是否参与缓存键。

推流侧同样只做到"能用"：没有推流鉴权（任何人知道流名就能推）、没有录制回看与 DVR、没有多路混流/转推、没有 B 帧与硬件编码开关（固定 libx264 `veryfast`）、也没有 WebRTC 级别的低延迟（HLS 天然 2~3 个分片的延迟）。
