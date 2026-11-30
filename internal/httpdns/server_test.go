package httpdns

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/matthewliu58/SkyCast/internal/config"
)

func testConfig() config.DNSConfig {
	return config.DNSConfig{
		Listen:         ":0",
		Zone:           "skycast.test",
		TTL:            30,
		MaxTTL:         60,
		MaxAnswers:     2,
		FallbackRegion: "bj",
		Regions: []config.Region{
			{Name: "bj", CIDRs: []string{"127.0.0.0/8", "10.1.0.0/16"}},
			{Name: "sh", CIDRs: []string{"10.2.0.0/16"}},
		},
		Nodes: []config.Node{
			{Name: "edge-bj-1", IP: "10.0.0.11", Region: "bj", Weight: 100},
			{Name: "edge-bj-2", IP: "10.0.0.12", Region: "bj", Weight: 50},
			{Name: "edge-sh-1", IP: "10.0.0.21", Region: "sh", Weight: 100},
		},
		Domains: []config.Domain{
			{Name: "cdn.skycast.test", TTL: 30},
			{Name: "live.skycast.test", TTL: 10},
		},
	}
}

func newTestServer(t *testing.T, mutate func(*config.DNSConfig)) *Server {
	t.Helper()
	cfg := testConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv
}

type dnsResponse struct {
	DNS []struct {
		IP     string `json:"ip"`
		TTL    int    `json:"ttl"`
		Node   string `json:"node"`
		Region string `json:"region"`
	} `json:"dns"`
	ClientIP string `json:"client_ip"`
	Region   string `json:"region"`
	TTL      int    `json:"ttl"`
	Code     string `json:"code"`
}

func call(t *testing.T, srv *Server, target string) (*httptest.ResponseRecorder, dnsResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	srv.Handler().ServeHTTP(rec, req)
	var out dnsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil && rec.Code == http.StatusOK {
		t.Fatalf("解析响应失败: %v, body=%s", err, rec.Body.String())
	}
	return rec, out
}

func TestResolveByClientRegion(t *testing.T) {
	srv := newTestServer(t, nil)

	rec, body := call(t, srv, "/d?dn=cdn.skycast.test&ip=10.1.2.3")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if body.Region != "bj" {
		t.Fatalf("区域 = %q, 期望 bj", body.Region)
	}
	if len(body.DNS) == 0 || len(body.DNS) > 2 {
		t.Fatalf("应答数量 = %d, 期望 1~2", len(body.DNS))
	}
	for _, a := range body.DNS {
		if !strings.HasPrefix(a.IP, "10.0.0.1") {
			t.Fatalf("应返回北京节点, 实际 %s", a.IP)
		}
		if a.Region != "bj" {
			t.Fatalf("节点区域 = %q, 期望 bj", a.Region)
		}
		if a.TTL != 30 {
			t.Fatalf("TTL = %d, 期望 30", a.TTL)
		}
	}

	_, sh := call(t, srv, "/d?dn=cdn.skycast.test&ip=10.2.9.9")
	if sh.Region != "sh" {
		t.Fatalf("区域 = %q, 期望 sh", sh.Region)
	}
	for _, a := range sh.DNS {
		if a.IP != "10.0.0.21" {
			t.Fatalf("应返回上海节点, 实际 %s", a.IP)
		}
	}
}

func TestUnknownClientIPFallsBack(t *testing.T) {
	srv := newTestServer(t, nil)
	_, body := call(t, srv, "/d?dn=cdn.skycast.test&ip=8.8.8.8")
	if body.Region != "bj" {
		t.Fatalf("未知 IP 应回落到 fallbackRegion bj, 实际 %q", body.Region)
	}
	if len(body.DNS) == 0 {
		t.Fatal("未知 IP 仍应返回节点")
	}
}

func TestClientIPFromXForwardedFor(t *testing.T) {
	srv := newTestServer(t, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/d?dn=cdn.skycast.test", nil)
	req.Header.Set("X-Forwarded-For", "10.2.1.1, 172.16.0.1")
	srv.Handler().ServeHTTP(rec, req)

	var body dnsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.ClientIP != "10.2.1.1" {
		t.Fatalf("client_ip = %q, 期望取 XFF 首段", body.ClientIP)
	}
	if body.Region != "sh" {
		t.Fatalf("区域 = %q, 期望 sh", body.Region)
	}
}

func TestParameterErrors(t *testing.T) {
	srv := newTestServer(t, nil)

	rec, _ := call(t, srv, "/d")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺少 dn 应返回 400, 实际 %d", rec.Code)
	}
	rec, body := call(t, srv, "/d?dn=unknown.skycast.test&ip=10.1.2.3")
	if rec.Code != http.StatusNotFound || body.Code != "DomainNotFound" {
		t.Fatalf("未知域名应返回 404/DomainNotFound, 实际 %d/%s", rec.Code, body.Code)
	}
}

func TestTTLClampAndDomainDefault(t *testing.T) {
	srv := newTestServer(t, nil)

	_, body := call(t, srv, "/d?dn=cdn.skycast.test&ip=10.1.2.3&ttl=9999")
	if body.TTL != 60 {
		t.Fatalf("TTL 应被夹到 maxTTL=60, 实际 %d", body.TTL)
	}
	_, live := call(t, srv, "/d?dn=live.skycast.test&ip=10.1.2.3")
	if live.TTL != 10 {
		t.Fatalf("直播域名 TTL 应为 10, 实际 %d", live.TTL)
	}
}

func TestMaxAnswers(t *testing.T) {
	srv := newTestServer(t, func(cfg *config.DNSConfig) { cfg.MaxAnswers = 1 })
	_, body := call(t, srv, "/d?dn=cdn.skycast.test&ip=10.1.2.3")
	if len(body.DNS) != 1 {
		t.Fatalf("应答数量 = %d, 期望 1", len(body.DNS))
	}
}

func TestUnhealthyNodesAreSkipped(t *testing.T) {
	srv := newTestServer(t, nil)
	srv.Registry().SetHealthy("edge-bj-1", false)
	srv.Registry().SetHealthy("edge-bj-2", false)

	_, body := call(t, srv, "/d?dn=cdn.skycast.test&ip=10.1.2.3")
	if len(body.DNS) == 0 {
		t.Fatal("北京节点全挂时应跨区域调度而不是无应答")
	}
	for _, a := range body.DNS {
		if a.Region != "sh" {
			t.Fatalf("应调度到健康的上海节点, 实际 %+v", a)
		}
	}
}

func TestAllNodesUnhealthyStillAnswers(t *testing.T) {
	srv := newTestServer(t, nil)
	for _, n := range srv.cfg.Nodes {
		srv.Registry().SetHealthy(n.Name, false)
	}
	_, body := call(t, srv, "/d?dn=cdn.skycast.test&ip=10.1.2.3")
	if len(body.DNS) == 0 {
		t.Fatal("全部节点不健康时应降级返回，保持可用性")
	}
}

func TestNodesEndpoint(t *testing.T) {
	srv := newTestServer(t, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nodes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态 = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "edge-bj-1") {
		t.Fatalf("节点列表缺少 edge-bj-1: %s", rec.Body.String())
	}
}

func TestGeoResolverLongestPrefix(t *testing.T) {
	geo, err := NewGeoResolver([]config.Region{
		{Name: "any", CIDRs: []string{"10.0.0.0/8"}},
		{Name: "bj", CIDRs: []string{"10.1.0.0/16"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if region, ok := geo.LookupIP("10.1.2.3"); !ok || region != "bj" {
		t.Fatalf("最长前缀匹配失败: %q %v", region, ok)
	}
	if region, ok := geo.LookupIP("10.9.9.9"); !ok || region != "any" {
		t.Fatalf("宽泛网段匹配失败: %q %v", region, ok)
	}
	if _, ok := geo.LookupIP("192.168.1.1"); ok {
		t.Fatal("未登记的网段不应匹配")
	}
	if _, ok := geo.LookupIP("not-an-ip"); ok {
		t.Fatal("非法 IP 不应匹配")
	}
}

func TestInvalidCIDR(t *testing.T) {
	if _, err := NewGeoResolver([]config.Region{{Name: "bad", CIDRs: []string{"10.1.0.0/33"}}}); err == nil {
		t.Fatal("非法 CIDR 应返回错误")
	}
}

func TestClientIPHelper(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/d", nil)
	req.RemoteAddr = "203.0.113.7:51234"
	if got := clientIP(req, ""); got != "203.0.113.7" {
		t.Fatalf("clientIP = %q", got)
	}
	if got := clientIP(req, "1.2.3.4"); got != "1.2.3.4" {
		t.Fatalf("显式参数优先, 实际 %q", got)
	}
}
