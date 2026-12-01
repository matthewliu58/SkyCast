package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/matthewliu58/SkyCast/internal/logging"
)

func newTestServer(t *testing.T, ttl int) (*httptest.Server, *Server) {
	t.Helper()
	s, err := New(Config{Listen: ":0", HeartbeatTTL: ttl}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, s
}

func post(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func register(t *testing.T, base, role, node, addr string) {
	t.Helper()
	resp := post(t, base+"/register", `{"role":"`+role+`","node":"`+node+`","addr":"`+addr+`"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("注册 %s 失败: %d", node, resp.StatusCode)
	}
}

func route(t *testing.T, base, role string) []string {
	t.Helper()
	resp, err := http.Get(base + "/route?role=" + role)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("route 失败: %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Request-ID") == "" {
		t.Fatal("响应缺少 X-Request-ID")
	}
	var out struct {
		Upstreams []string `json:"upstreams"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Upstreams
}

// 三级拓扑：edge 拿到 relay 地址，relay 拿到源站地址，源站没有上游。
func TestRouteTopology(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-demo", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-demo-1", "127.0.0.1:8081")

	if got := route(t, ts.URL, "edge"); len(got) != 1 || got[0] != "127.0.0.1:8090" {
		t.Fatalf("edge 上游应为 relay 地址, got %v", got)
	}
	if got := route(t, ts.URL, "relay"); len(got) != 1 || got[0] != "127.0.0.1:9100" {
		t.Fatalf("relay 上游应为源站地址, got %v", got)
	}
	if got := route(t, ts.URL, "origin"); len(got) != 0 {
		t.Fatalf("源站不应有上游, got %v", got)
	}
}

func TestRegisterValidation(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	cases := []string{
		`{"role":"cdn","node":"x","addr":"127.0.0.1:8080"}`, // 非法 role
		`{"role":"edge","node":"","addr":"127.0.0.1:8080"}`, // 缺 node
		`{"role":"edge","node":"x","addr":"127.0.0.1"}`,     // addr 缺端口
		`{"role":"edge","node":"x","addr":":8080"}`,         // addr 缺主机
	}
	for _, body := range cases {
		resp := post(t, ts.URL+"/register", body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("期望 400, got %d (body=%s)", resp.StatusCode, body)
		}
	}
}

// 心跳超时后节点从路径中摘除；续约后恢复。
func TestHeartbeatExpiry(t *testing.T) {
	ts, _ := newTestServer(t, 1)
	register(t, ts.URL, "relay", "relay-demo", "127.0.0.1:8090")
	if got := route(t, ts.URL, "edge"); len(got) != 1 {
		t.Fatalf("注册后应可路由, got %v", got)
	}
	time.Sleep(1100 * time.Millisecond)
	if got := route(t, ts.URL, "edge"); len(got) != 0 {
		t.Fatalf("心跳超时应摘除, got %v", got)
	}
	resp := post(t, ts.URL+"/heartbeat", `{"node":"relay-demo"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("心跳续约失败: %d", resp.StatusCode)
	}
	if got := route(t, ts.URL, "edge"); len(got) != 1 {
		t.Fatalf("续约后应恢复, got %v", got)
	}
}

// 多个上游时轮转首选，分摊负载。
func TestRouteRoundRobin(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "relay", "relay-a", "127.0.0.1:8090")
	register(t, ts.URL, "relay", "relay-b", "127.0.0.1:8091")
	seen := map[string]bool{}
	for i := 0; i < 4; i++ {
		got := route(t, ts.URL, "edge")
		if len(got) != 2 {
			t.Fatalf("应返回全部健康上游, got %v", got)
		}
		seen[got[0]] = true
	}
	if len(seen) != 2 {
		t.Fatalf("首选上游应轮转覆盖两个 relay, got %v", seen)
	}
}

func TestUnregister(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "relay", "relay-demo", "127.0.0.1:8090")
	resp := post(t, ts.URL+"/unregister", `{"node":"relay-demo"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("下线失败: %d", resp.StatusCode)
	}
	if got := route(t, ts.URL, "edge"); len(got) != 0 {
		t.Fatalf("下线后不应可路由, got %v", got)
	}
}

// 上报指标与探测结果：/nodes 带指标，/probes 可查，未注册节点上报被拒。
func TestReportAndProbes(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "edge", "edge-demo-1", "127.0.0.1:8081")

	resp := post(t, ts.URL+"/report", `{"node":"edge-demo-1","metrics":{"cpuPercent":12.5,"numCPU":8,"memSys":1048576},"probes":[{"target":"127.0.0.1:9100","ok":true,"latencyMs":1.2}]}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("上报失败: %d", resp.StatusCode)
	}

	// 未注册节点上报 -> 404
	resp = post(t, ts.URL+"/report", `{"node":"ghost"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未注册上报应 404, got %d", resp.StatusCode)
	}

	// /nodes 应带上指标
	r, err := http.Get(ts.URL + "/nodes")
	if err != nil {
		t.Fatal(err)
	}
	var nodes struct {
		Nodes []struct {
			Node    string `json:"node"`
			Metrics *struct {
				NumCPU int `json:"numCPU"`
			} `json:"metrics"`
		} `json:"nodes"`
	}
	_ = json.NewDecoder(r.Body).Decode(&nodes)
	r.Body.Close()
	found := false
	for _, n := range nodes.Nodes {
		if n.Node == "edge-demo-1" && n.Metrics != nil && n.Metrics.NumCPU == 8 {
			found = true
		}
	}
	if !found {
		t.Fatalf("/nodes 未带上报指标: %+v", nodes)
	}

	// /probes 应能查到探测结果
	r, err = http.Get(ts.URL + "/probes?node=edge-demo-1")
	if err != nil {
		t.Fatal(err)
	}
	var probes struct {
		Count  int `json:"count"`
		Probes []struct {
			From   string `json:"from"`
			Target string `json:"target"`
			OK     bool   `json:"ok"`
		} `json:"probes"`
	}
	_ = json.NewDecoder(r.Body).Decode(&probes)
	r.Body.Close()
	if probes.Count != 1 || probes.Probes[0].From != "edge-demo-1" || !probes.Probes[0].OK {
		t.Fatalf("探测矩阵异常: %+v", probes)
	}
}

// 探测任务下发：edge 领到上游 relay + 对等 edge，不含自己。
func TestTasks(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-demo", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-demo-1", "127.0.0.1:8081")
	register(t, ts.URL, "edge", "edge-demo-2", "127.0.0.1:8082")

	r, err := http.Get(ts.URL + "/tasks?node=edge-demo-1")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var out struct {
		Tasks []struct {
			Target string `json:"target"`
			URL    string `json:"url"`
		} `json:"tasks"`
	}
	_ = json.NewDecoder(r.Body).Decode(&out)
	targets := map[string]bool{}
	for _, task := range out.Tasks {
		targets[task.Target] = true
		if task.URL != "http://"+task.Target+"/healthz" {
			t.Fatalf("探测 URL 异常: %+v", task)
		}
	}
	if len(out.Tasks) != 2 || !targets["127.0.0.1:8090"] || !targets["127.0.0.1:8082"] || targets["127.0.0.1:8081"] {
		t.Fatalf("edge 任务应为 relay + 对等 edge（不含自己）, got %+v", out.Tasks)
	}

	// relay 的任务应含源站
	r2, err := http.Get(ts.URL + "/tasks?node=relay-demo")
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	var out2 struct {
		Tasks []struct {
			Target string `json:"target"`
		} `json:"tasks"`
	}
	_ = json.NewDecoder(r2.Body).Decode(&out2)
	if len(out2.Tasks) != 1 || out2.Tasks[0].Target != "127.0.0.1:9100" {
		t.Fatalf("relay 任务应为源站, got %+v", out2.Tasks)
	}
}

// 配置加载：默认值补齐、自定义值保留、非法 JSON 报错。
func TestLoadConfig(t *testing.T) {
	cfg, err := LoadConfig(strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8060" || cfg.HeartbeatTTL != 30 || cfg.ProbeInterval != 10 {
		t.Fatalf("默认值异常: %+v", cfg)
	}
	cfg, err = LoadConfig(strings.NewReader(`{"listen":":9999","heartbeatTTL":5,"probeInterval":3}`))
	if err != nil || cfg.Listen != ":9999" || cfg.HeartbeatTTL != 5 || cfg.ProbeInterval != 3 {
		t.Fatalf("自定义值应保留: %+v, err=%v", cfg, err)
	}
	if _, err := LoadConfig(strings.NewReader(`{bad`)); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}

// 心跳异常分支：错误方法 405、非法 JSON 400、未注册 404。
func TestHeartbeatValidation(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	r, err := http.Get(ts.URL + "/heartbeat")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应 405, got %d", r.StatusCode)
	}
	resp := post(t, ts.URL+"/heartbeat", `{bad`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400, got %d", resp.StatusCode)
	}
	resp = post(t, ts.URL+"/heartbeat", `{"node":"ghost"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未注册应 404, got %d", resp.StatusCode)
	}
}

// 下线：支持 DELETE + query 参数形式；不存在 404；错误方法 405。
func TestUnregisterForms(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "relay", "relay-demo", "127.0.0.1:8090")
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/unregister?node=relay-demo", nil)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("DELETE+query 下线应 200, got %d", r.StatusCode)
	}
	resp := post(t, ts.URL+"/unregister", `{"node":"ghost"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("不存在应 404, got %d", resp.StatusCode)
	}
	r, err = http.Get(ts.URL + "/unregister?node=x")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应 405, got %d", r.StatusCode)
	}
}

// 上报异常分支：错误方法 405、非法 JSON 400。
func TestReportValidation(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	r, err := http.Get(ts.URL + "/report")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应 405, got %d", r.StatusCode)
	}
	resp := post(t, ts.URL+"/report", `{bad`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400, got %d", resp.StatusCode)
	}
}

// /route 带未注册的 node：退回轮转而不是报错。
func TestRouteUnknownRequesterFallsBack(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "relay", "relay-demo", "127.0.0.1:8090")
	var out struct {
		Upstreams []string `json:"upstreams"`
		Algo      string   `json:"algo"`
	}
	getJSON(t, ts.URL+"/route?role=edge&node=ghost", &out)
	if out.Algo != "round-robin" || len(out.Upstreams) != 1 {
		t.Fatalf("未注册 requester 应退回轮转, got %+v", out)
	}
}

// /healthz、根路径接口清单、未知路径 404。
func TestHealthAndRoot(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	var health struct {
		OK      bool   `json:"ok"`
		Service string `json:"service"`
	}
	getJSON(t, ts.URL+"/healthz", &health)
	if !health.OK || health.Service != "controller" {
		t.Fatalf("healthz 异常: %+v", health)
	}
	r, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 4096)
	n, _ := r.Body.Read(body)
	r.Body.Close()
	if !strings.Contains(string(body[:n]), "/topology") {
		t.Fatal("根路径应列出接口清单")
	}
	r, err = http.Get(ts.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("未知路径应 404, got %d", r.StatusCode)
	}
}

// /logs：未启用入库 404；启用后可按 trace 反查。
func TestLogs(t *testing.T) {
	ts, s := newTestServer(t, 30)
	r, err := http.Get(ts.URL + "/logs")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("未启用入库应 404, got %d", r.StatusCode)
	}

	dir := t.TempDir()
	logger, store, closeFn, err := logging.Setup(logging.Config{
		Service: "controller", Node: "controller", Level: "info",
		Dir: dir, DBPath: dir + "/test.db",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	s.log = logger
	s.SetLogStore(store)
	register(t, ts.URL, "relay", "relay-demo", "127.0.0.1:8090")

	var out struct {
		Count int `json:"count"`
		Logs  []struct {
			Trace string `json:"trace"`
			Msg   string `json:"msg"`
		} `json:"logs"`
	}
	getJSON(t, ts.URL+"/logs?limit=10", &out)
	// 入库是 200ms 批量异步写，轮询等待落库。
	for i := 0; i < 20 && out.Count == 0; i++ {
		time.Sleep(150 * time.Millisecond)
		getJSON(t, ts.URL+"/logs?limit=10", &out)
	}
	if out.Count == 0 {
		t.Fatal("注册事件应已入库")
	}
	trace := out.Logs[0].Trace
	getJSON(t, ts.URL+"/logs?trace="+trace, &out)
	if out.Count != 1 || out.Logs[0].Trace != trace {
		t.Fatalf("按 trace 反查异常: %+v", out)
	}
}
