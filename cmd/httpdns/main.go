// Command httpdns 启动自研的 HTTP DNS 调度服务。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
	"github.com/matthewliu58/SkyCast/internal/httpdns"
	"github.com/matthewliu58/SkyCast/internal/logging"
)

func main() {
	var (
		cfgPath  = flag.String("config", "config/dns.json", "调度配置文件路径")
		listen   = flag.String("listen", "", "覆盖监听地址，例如 :8053")
		logLevel = flag.String("log-level", "info", "日志级别 debug/info/warn/error")
	)
	flag.Parse()

	cfg, err := config.LoadDNS(*cfgPath)
	if err != nil {
		fatal(err)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}

	log := logging.New(*logLevel)
	srv, err := httpdns.New(cfg, log)
	if err != nil {
		fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 节点健康探测：启动即做一轮，之后按 interval 周期执行。
	srv.StartHealth(ctx)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if err != nil {
			fatal(err)
		}
	case <-ctx.Done():
		log.Info("收到退出信号，开始优雅关闭")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("关闭失败", "err", err)
		}
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "httpdns: %v\n", err)
	os.Exit(1)
}
