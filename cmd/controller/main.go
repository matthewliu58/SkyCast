// Command controller 启动控制面调度服务：节点注册/心跳、上游路径下发。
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

	"github.com/matthewliu58/SkyCast/internal/controller"
	"github.com/matthewliu58/SkyCast/internal/logging"
)

func main() {
	var (
		cfgPath = flag.String("config", "config/controller.json", "控制面配置文件路径")
		listen  = flag.String("listen", "", "覆盖监听地址，例如 :8060")
		logDir  = flag.String("log-dir", "", "覆盖日志目录（落盘与入库）")
	)
	flag.Parse()

	f, err := os.Open(*cfgPath)
	if err != nil {
		fatal(err)
	}
	cfg, err := controller.LoadConfig(f)
	f.Close()
	if err != nil {
		fatal(err)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *logDir != "" {
		cfg.Log.Dir = *logDir
		cfg.Log.DBPath = filepath.Join(*logDir, "controller.db")
	}

	log, logDB, closeLog, err := logging.Setup(logging.Config{
		Service: "controller", Node: "controller", Level: cfg.Log.Level,
		Dir: cfg.Log.Dir, File: cfg.Log.File,
		DBPath: cfg.Log.DBPath, DBMaxAge: cfg.Log.DBMaxAge,
	})
	if err != nil {
		fatal(err)
	}
	defer closeLog()

	srv, err := controller.New(cfg, log)
	if err != nil {
		fatal(err)
	}
	srv.SetLogStore(logDB)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
	fmt.Fprintf(os.Stderr, "controller: %v\n", err)
	os.Exit(1)
}
