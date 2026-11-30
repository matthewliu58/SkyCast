BIN := bin
GO := go

.PHONY: all build test race e2e e2e-live e2e-relay demo-relay run-origin run-mockorigin run-edge run-relay run-edge-relay run-dns run-controller dnsgen bootstrap fmt vet clean

all: build

build:
	$(GO) build -o $(BIN)/edge ./cmd/edge
	$(GO) build -o $(BIN)/relay ./cmd/relay
	$(GO) build -o $(BIN)/httpdns ./cmd/httpdns
	$(GO) build -o $(BIN)/mockorigin ./cmd/mockorigin
	$(GO) build -o $(BIN)/origin ./cmd/origin
	$(GO) build -o $(BIN)/pushcli ./cmd/pushcli
	$(GO) build -o $(BIN)/pullcli ./cmd/pullcli
	$(GO) build -o $(BIN)/dnsgen ./cmd/dnsgen
	$(GO) build -o $(BIN)/controller ./cmd/controller

test:
	$(GO) test ./... -count=1

race:
	$(GO) test ./... -race -count=1

e2e:
	./scripts/e2e.sh

# 需要 ffmpeg/ffprobe；缺失时脚本会提示并跳过。
e2e-live:
	./scripts/e2e-live.sh

# 两级拓扑：源站 + relay + 两个 edge（零外部依赖）
e2e-relay:
	./scripts/e2e-relay.sh

# 本机全流程演示：推流 -> 转码 -> relay -> 双 edge，验证后保持运行供浏览器体验（需 ffmpeg）
demo-relay:
	./scripts/demo-relay-live.sh

# 安装/校验 Go、ffmpeg、CoreDNS（幂等，不会改动 shell 配置）
bootstrap:
	./scripts/bootstrap.sh

# 真实源站：推流接入 + 多码率转码 + HLS 分发 + 内置网页客户端
# 浏览器打开 http://127.0.0.1:9100/ 即可推流/观看
run-origin: build
	./$(BIN)/origin -config config/origin.json -web web

# 零依赖联调桩源站（点播文件 + 直播模拟 + 回源计数）
run-mockorigin: build
	./$(BIN)/mockorigin -listen :9000 -seed 8

run-edge: build
	./$(BIN)/edge -config config/edge.json

# 中间层：多个 edge 向 relay 回源，relay 再向源站回源
run-relay: build
	./$(BIN)/relay -config config/relay.json

# 上游指向 relay 的边缘节点（配合 run-relay 使用）
run-edge-relay: build
	./$(BIN)/edge -config config/edge-relay.json

run-dns: build
	./$(BIN)/httpdns -config config/dns.json

# 控制面：节点注册/心跳，为 edge/relay 下发上游路径（IP:port 列表）
run-controller: build
	./$(BIN)/controller -config config/controller.json

dnsgen:
	$(GO) run ./cmd/dnsgen -config config/dns.json -out deploy/coredns

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

clean:
	rm -rf $(BIN) data .e2e
