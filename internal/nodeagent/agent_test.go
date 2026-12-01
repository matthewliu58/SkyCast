package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/matthewliu58/SkyCast/internal/controller"
)

func TestAddrFromListen(t *testing.T) {
	cases := map[string]string{
		":8081":         "127.0.0.1:8081",
		"0.0.0.0:8090":  "127.0.0.1:8090",
		"10.0.0.5:9100": "10.0.0.5:9100",
		"[::]:8082":     "127.0.0.1:8082",
	}
	for in, want := range cases {
		if got := AddrFromListen(in); got != want {
			t.Fatalf("AddrFromListen(%q) = %q, want %q", in, got, want)
		}
	}
	// 非法监听地址原样返回，不 panic。
	if got := AddrFromListen("bad"); got != "bad" {
		t.Fatalf("非法地址应原样返回, got %q", got)
	}
}

func TestCollectMetrics(t *testing.T) {
	a := New(Config{Controller: "http://127.0.0.1:1", Role: "edge", Node: "x", Addr: "127.0.0.1:1"}, nil)
	m := a.collect()
	if m.NumCPU <= 0 || m.MemSys == 0 || m.Goroutines <= 0 {
		t.Fatalf("基础指标异常: %+v", m)
	}
	if m.HostMemTotal == 0 {
		t.Fatalf("darwin/linux 上应能取到主机内存: %+v", m)
	}
}

// 端到端：真实 controller + 探测目标，agent 注册 -> 领任务 -> 探测 -> 上报。
func TestAgentEndToEnd(t *testing.T) {
	// 探测目标：一个健康的“relay”（edge 的探测对象是上游 relay）。
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	targetAddr := target.Listener.Addr().String()

	ctl, err := controller.New(controller.Config{Listen: ":0", HeartbeatTTL: 30}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctlSrv := httptest.NewServer(ctl.Handler())
	defer ctlSrv.Close()

	// 预注册 relay 节点，让 edge 有探测任务可领。
	regBody, _ := json.Marshal(map[string]string{"role": "relay", "node": "relay-test", "addr": targetAddr})
	resp, err := http.Post(ctlSrv.URL+"/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	a := New(Config{
		Controller: ctlSrv.URL, Role: "edge", Node: "edge-test",
		Addr: "127.0.0.1:18081", Interval: 50 * time.Millisecond,
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go a.Run(ctx)

	// 等待 agent 完成注册 + 至少一轮上报。
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(60 * time.Millisecond)
		r, err := http.Get(ctlSrv.URL + "/nodes")
		if err != nil {
			continue
		}
		var out struct {
			Nodes []struct {
				Node    string              `json:"node"`
				Metrics *controller.Metrics `json:"metrics"`
			} `json:"nodes"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		r.Body.Close()
		for _, n := range out.Nodes {
			if n.Node == "edge-test" && n.Metrics != nil && n.Metrics.NumCPU > 0 {
				// 指标已上报，再验证探测矩阵。
				pr, err := http.Get(ctlSrv.URL + "/probes?node=edge-test")
				if err != nil {
					t.Fatal(err)
				}
				var probes struct {
					Count  int `json:"count"`
					Probes []struct {
						From      string  `json:"from"`
						Target    string  `json:"target"`
						OK        bool    `json:"ok"`
						LatencyMs float64 `json:"latencyMs"`
					} `json:"probes"`
				}
				_ = json.NewDecoder(pr.Body).Decode(&probes)
				pr.Body.Close()
				if probes.Count == 0 || !probes.Probes[0].OK || probes.Probes[0].Target != targetAddr {
					t.Fatalf("探测结果异常: %+v", probes)
				}
				return
			}
		}
	}
	t.Fatal("超时：agent 未完成注册与上报")
}

// 探测失败分支：目标宕机、HTTP 500、非法 URL 都应记录 ok=false + 错误信息。
func TestProbeFailureCases(t *testing.T) {
	a := New(Config{Controller: "http://127.0.0.1:1", Role: "edge", Node: "x", Addr: "127.0.0.1:1"}, nil)
	ctx := context.Background()

	// 目标已关闭：连接失败。
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadAddr := dead.Listener.Addr().String()
	dead.Close()
	p := a.probe(ctx, deadAddr, "http://"+deadAddr+"/healthz")
	if p.OK || p.Err == "" {
		t.Fatalf("宕机目标应 ok=false 且带错误: %+v", p)
	}

	// 目标返回 500。
	sick := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer sick.Close()
	sickAddr := sick.Listener.Addr().String()
	p = a.probe(ctx, sickAddr, "http://"+sickAddr+"/healthz")
	if p.OK || p.Err != "HTTP 500" {
		t.Fatalf("500 目标应 ok=false, err=HTTP 500: %+v", p)
	}

	// 非法 URL：请求构造失败。
	p = a.probe(ctx, "x", "://bad")
	if p.OK || p.Err == "" {
		t.Fatalf("非法 URL 应记录错误: %+v", p)
	}
}

// 控制面重启丢注册表（/report 返 404）后，agent 应自动重新注册。
func TestRunReRegisterAfter404(t *testing.T) {
	var registers, reports atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		registers.Add(1)
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/tasks", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"tasks":[]}`))
	})
	mux.HandleFunc("/report", func(w http.ResponseWriter, r *http.Request) {
		// 首次上报成功，之后一律 404，模拟控制面重启。
		if reports.Add(1) == 1 {
			w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ctlSrv := httptest.NewServer(mux)
	defer ctlSrv.Close()

	a := New(Config{
		Controller: ctlSrv.URL, Role: "edge", Node: "edge-test",
		Addr: "127.0.0.1:18081", Interval: 20 * time.Millisecond,
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	a.Run(ctx)

	if registers.Load() < 2 {
		t.Fatalf("404 后应重新注册, registers=%d reports=%d", registers.Load(), reports.Load())
	}
}
