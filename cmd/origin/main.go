// Command origin 启动推流源站：WebSocket 接流 -> ffmpeg 多码率转码 -> HLS 分发 + 网页客户端。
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
	"github.com/matthewliu58/SkyCast/internal/logging"
	"github.com/matthewliu58/SkyCast/internal/nodeagent"
	"github.com/matthewliu58/SkyCast/internal/originsvc"
)

func main() {
	var (
		cfgPath = flag.String("config", "config/origin.json", "源站配置文件路径")
		listen  = flag.String("listen", "", "覆盖监听地址，例如 :9100")
		media   = flag.String("media", "", "覆盖 HLS 输出目录")
		web     = flag.String("web", "", "覆盖网页目录")
		ffmpeg  = flag.String("ffmpeg", "", "覆盖 ffmpeg 可执行文件路径")
		ctl     = flag.String("controller", "", "覆盖控制面地址，例如 http://127.0.0.1:8060")
		logDir  = flag.String("log-dir", "", "覆盖日志目录（落盘与入库）")
	)
	flag.Parse()

	cfg, err := config.LoadOrigin(*cfgPath)
	if err != nil {
		fatal(err)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *media != "" {
		cfg.MediaDir = *media
	}
	if *web != "" {
		cfg.WebDir = *web
	}
	if *ffmpeg != "" {
		cfg.FFmpeg = *ffmpeg
	}
	if *ctl != "" {
		cfg.Controller = *ctl
	}
	if *logDir != "" {
		cfg.Log.Dir = *logDir
		cfg.Log.DBPath = filepath.Join(*logDir, "origin.db")
	}

	log, logDB, closeLog, err := logging.Setup(logging.Config{
		Service: "origin", Node: "origin", Level: cfg.Log.Level,
		Dir: cfg.Log.Dir, File: cfg.Log.File,
		MaxBytes: cfg.Log.MaxBytes, Backups: cfg.Log.Backups,
		DBPath: cfg.Log.DBPath, DBMaxAge: cfg.Log.DBMaxAge,
	})
	if err != nil {
		fatal(err)
	}
	defer closeLog()
	srv, err := originsvc.New(cfg, log)
	if err != nil {
		fatal(err)
	}
	srv.SetLogStore(logDB)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 控制面代理：源站也是节点，同样注册/心跳/探测上报。
	if cfg.Controller != "" {
		ag := nodeagent.New(nodeagent.Config{
			Controller: cfg.Controller, Role: "origin", Node: "origin",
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
		log.Info("收到退出信号，停止推流与转码进程")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Error("关闭失败", "err", err)
		}
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "origin: %v\n", err)
	os.Exit(1)
}
