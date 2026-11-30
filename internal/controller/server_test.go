package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
