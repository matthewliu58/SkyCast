// Package nodeagent 是节点侧的控制面代理：
// 启动时向 controller 注册，周期采集本机指标、执行下发的探测任务并上报。
// edge / relay / origin 共用。
package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/matthewliu58/SkyCast/internal/controller"
)

// Config 是代理参数。
type Config struct {
	Controller string // 控制面地址，如 http://127.0.0.1:8060
	Role       string // edge / relay / origin
	Node       string // 节点名
	Addr       string // 本节点对外 IP:port
	Interval   time.Duration
}

// Agent 是节点代理。
type Agent struct {
	cfg    Config
	log    *slog.Logger
	client *http.Client
	start  time.Time

	prevCPU  time.Duration
	prevWall time.Time
}

// New 构造代理；Interval 缺省 10s。
func New(cfg Config, logger *slog.Logger) *Agent {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Second
	}
	cfg.Controller = strings.TrimRight(cfg.Controller, "/")
	return &Agent{
		cfg:    cfg,
		log:    logger,
		client: &http.Client{Timeout: 3 * time.Second},
		start:  time.Now(),
	}
}

// AddrFromListen 把监听地址转成对外 IP:port：省略主机时按 127.0.0.1 上报。
func AddrFromListen(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// Run 阻塞运行：注册 -> 周期（采集 + 领任务 + 探测 + 上报），ctx 取消即退出。
func (a *Agent) Run(ctx context.Context) {
	registered := false
	ticker := time.NewTicker(a.cfg.Interval)
	defer ticker.Stop()
	for {
		if !registered {
			if err := a.register(ctx); err != nil {
				a.log.Warn("控制面注册失败，稍后重试", "controller", a.cfg.Controller, "err", err)
			} else {
				registered = true
				a.log.Info("控制面注册成功", "controller", a.cfg.Controller,
					"role", a.cfg.Role, "node", a.cfg.Node, "addr", a.cfg.Addr)
			}
		}
		if registered {
			if err := a.cycle(ctx); err != nil {
				a.log.Warn("控制面上报失败", "err", err)
				if strings.Contains(err.Error(), "404") {
					registered = false // 控制面重启丢了注册表，下轮重新注册
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *Agent) register(ctx context.Context) error {
	body, _ := json.Marshal(map[string]string{
		"role": a.cfg.Role, "node": a.cfg.Node, "addr": a.cfg.Addr,
	})
	return a.post(ctx, "/register", body, nil)
}

// cycle 完成一轮：采集指标 -> 领探测任务 -> 执行 -> 上报。
func (a *Agent) cycle(ctx context.Context) error {
	metrics := a.collect()

	var tasksResp struct {
		Tasks []struct {
			Target string `json:"target"`
			URL    string `json:"url"`
		} `json:"tasks"`
	}
	if err := a.get(ctx, "/tasks?node="+a.cfg.Node, &tasksResp); err != nil {
		return fmt.Errorf("领取探测任务: %w", err)
	}
	probes := make([]controller.ProbeResult, 0, len(tasksResp.Tasks))
	for _, t := range tasksResp.Tasks {
		probes = append(probes, a.probe(ctx, t.Target, t.URL))
	}

	body, _ := json.Marshal(map[string]any{
		"node": a.cfg.Node, "metrics": metrics, "probes": probes,
	})
	return a.post(ctx, "/report", body, nil)
}

// probe 对目标做一次 HTTP 健康探测，记录连通性与时延。
func (a *Agent) probe(ctx context.Context, target, url string) controller.ProbeResult {
	p := controller.ProbeResult{Target: target, At: time.Now()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		p.Err = err.Error()
		return p
	}
	start := time.Now()
	resp, err := a.client.Do(req)
	p.LatencyMs = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		p.Err = err.Error()
		return p
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	p.OK = resp.StatusCode == http.StatusOK
	if !p.OK {
		p.Err = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return p
}

// collect 采集进程与主机基础指标（纯标准库）。
func (a *Agent) collect() controller.Metrics {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	m := controller.Metrics{
		NumCPU:       runtime.NumCPU(),
		MemAlloc:     ms.HeapAlloc,
		MemSys:       ms.Sys,
		HostMemTotal: hostMemTotal(),
		Goroutines:   runtime.NumGoroutine(),
		UptimeSec:    int64(time.Since(a.start).Seconds()),
	}
	// 进程 CPU：两次采样间 getrusage 的 CPU 时间增量 / 墙钟 / 核数。
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		cpu := time.Duration(ru.Utime.Sec)*time.Second + time.Duration(ru.Utime.Usec)*time.Microsecond +
			time.Duration(ru.Stime.Sec)*time.Second + time.Duration(ru.Stime.Usec)*time.Microsecond
		now := time.Now()
		if !a.prevWall.IsZero() && now.After(a.prevWall) {
			m.CPUPercent = float64(cpu-a.prevCPU) / float64(now.Sub(a.prevWall)) / float64(m.NumCPU) * 100
		}
		a.prevCPU, a.prevWall = cpu, now
	}
	return m
}

func (a *Agent) post(ctx context.Context, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.Controller+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return a.do(req, out)
}

func (a *Agent) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.Controller+path, nil)
	if err != nil {
		return err
	}
	return a.do(req, out)
}

func (a *Agent) do(req *http.Request, out any) error {
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: %d %s", req.Method, req.URL.Path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}
