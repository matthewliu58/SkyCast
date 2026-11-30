// Command pushcli 是一个最小的命令行推流客户端：
// 把本地媒体文件或标准输入按块通过 WebSocket 推给源站，用于无浏览器场景的联调与端到端测试。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/matthewliu58/SkyCast/internal/ws"
)

func main() {
	var (
		rawURL   = flag.String("url", "ws://127.0.0.1:9100/push?stream=app/demo", "推流地址")
		file     = flag.String("file", "", "媒体文件路径；为空且未指定 -stdin 时从标准输入读")
		useStdin = flag.Bool("stdin", false, "显式从标准输入读取")
		chunk    = flag.Int("chunk", 32<<10, "每帧发送的字节数")
		delay    = flag.Duration("delay", 0, "每帧之间的间隔，用于模拟实时推流")
		maxByte  = flag.Int64("max-bytes", 0, "最多发送多少字节，0 表示不限制")
	)
	flag.Parse()

	var src io.Reader = os.Stdin
	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			fatal(err)
		}
		defer f.Close()
		src = f
	} else if !*useStdin && len(flag.Args()) > 0 {
		f, err := os.Open(flag.Args()[0])
		if err != nil {
			fatal(err)
		}
		defer f.Close()
		src = f
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	conn, err := ws.Dial(ctx, *rawURL, nil)
	if err != nil {
		fatal(err)
	}
	defer conn.Close()

	// 源站会在拒绝推流时回一条文本消息，这里把它打印出来；
	// 收到自动分配的流 ID 时，顺手给出对应的拉流 URL。
	go func() {
		for {
			op, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if op == ws.OpText || op == ws.OpBinary {
				msg := string(data)
				fmt.Fprintf(os.Stderr, "服务端: %s\n", msg)
				if id, ok := strings.CutPrefix(msg, "流ID: "); ok {
					if u, perr := url.Parse(*rawURL); perr == nil {
						scheme := "http"
						if u.Scheme == "wss" {
							scheme = "https"
						}
						fmt.Fprintf(os.Stderr, "拉流地址: %s://%s/live/%s/master.m3u8（经 edge 拉流时把主机换成 edge 地址）\n",
							scheme, u.Host, id)
					}
				}
			}
		}
	}()

	buf := make([]byte, *chunk)
	var total int64
	start := time.Now()
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if err := conn.WriteMessage(ws.OpBinary, buf[:n]); err != nil {
				fatal(fmt.Errorf("推流中断: %w", err))
			}
			total += int64(n)
			if *delay > 0 {
				time.Sleep(*delay)
			}
			if *maxByte > 0 && total >= *maxByte {
				break
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				fatal(rerr)
			}
			break
		}
	}
	_ = conn.WriteMessage(ws.OpClose, nil)

	fmt.Fprintf(os.Stderr, "推送完成: %d 字节, 耗时 %s\n", total, time.Since(start).Truncate(time.Millisecond))
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "pushcli: %v\n", err)
	os.Exit(1)
}
