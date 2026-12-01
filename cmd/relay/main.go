// Command relay 启动 CDN 的中间层中继节点：多个 edge 向它回源，它再向源站回源。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
	"github.com/matthewliu58/SkyCast/internal/edge"
	"github.com/matthewliu58/SkyCast/internal/logging"
	"github.com/matthewliu58/SkyCast/internal/nodeagent"
)

func main() {
	var (
		cfgPath = flag.String("config", "config/relay.json", "relay 节点配置文件路径")
		listen  = flag.String("listen", "", "覆盖监听地址，例如 :8090")
		origin  = flag.String("origin", "", "覆盖源站地址，例如 http://127.0.0.1:9000")
		policy  = flag.String("policy", "", "覆盖缓存淘汰策略：lru / lfu")
		node    = flag.String("node", "", "覆盖节点名")
		ctl     = flag.String("controller", "", "覆盖控制面地址，例如 http://127.0.0.1:8060")
		logDir  = flag.String("log-dir", "", "覆盖日志目录（落盘与入库）")
	)
	flag.Parse()

	cfg, err := config.LoadEdge(*cfgPath)
	if err != nil {
		fatal(err)
	}
	// relay 入口强制角色，配置文件里 role 写错也不会退化成边缘行为。
	cfg.Role = "relay"
	if cfg.Live.DirectFromOrigin {
		fatal(fmt.Errorf("relay 角色不支持 live.directFromOrigin：中间层必须缓存分片以屏蔽源站"))
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *origin != "" {
		cfg.Origin = *origin
		cfg.Origins = nil
	}
	if *policy != "" {
		cfg.Cache.Policy = *policy
	}
	if *node != "" {
		cfg.Node = *node
	}
	if *ctl != "" {
		cfg.Controller = *ctl
	}
	if *logDir != "" {
		cfg.Log.Dir = *logDir
		cfg.Log.DBPath = filepath.Join(*logDir, "relay.db")
	}

	log, logDB, closeLog, err := logging.Setup(logging.Config{
		Service: cfg.Role, Node: cfg.Node, Level: cfg.Log.Level,
		Dir: cfg.Log.Dir, File: cfg.Log.File,
		MaxBytes: cfg.Log.MaxBytes, Backups: cfg.Log.Backups,
		DBPath: cfg.Log.DBPath, DBMaxAge: cfg.Log.DBMaxAge,
	})
	if err != nil {
		fatal(err)
	}
	defer closeLog()
	srv, err := edge.New(cfg, log)
	if err != nil {
		fatal(err)
	}
	srv.SetLogStore(logDB)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 控制面代理：自动注册 + 心跳 + 指标采集 + 探测上报。
	if cfg.Controller != "" {
		ag := nodeagent.New(nodeagent.Config{
			Controller: cfg.Controller, Role: cfg.Role, Node: cfg.Node,
			Addr: nodeagent.AddrFromListen(cfg.Listen),
		}, log)
		go ag.Run(ctx)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if err != nil {
			fatal(err)
		}
	case <-ctx.Done():
		log.Info("收到退出信号，开始优雅关闭")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("关闭失败", "err", err)
		}
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "relay: %v\n", err)
	os.Exit(1)
}
