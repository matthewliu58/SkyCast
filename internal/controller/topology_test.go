package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// reportProbes 以某节点名义上报一组成功探测。
func reportProbes(t *testing.T, base, node string, probes map[string]float64) {
	t.Helper()
	body := fmt.Sprintf(`{"node":%q,"probes":[`, node)
	first := true
	for addr, lat := range probes {
		if !first {
			body += ","
		}
		first = false
		body += fmt.Sprintf(`{"target":%q,"ok":true,"latencyMs":%v}`, addr, lat)
	}
	body += "]}"
	resp := post(t, base+"/report", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("上报探测失败: %d", resp.StatusCode)
	}
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	r, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("GET %s 失败: %d", url, r.StatusCode)
	}
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

// 拓扑图：成功探测生成带权实测边，权重 = 时延 + 目标 CPU 惩罚。
func TestTopologyGraph(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-1", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	reportProbes(t, ts.URL, "edge-1", map[string]float64{"127.0.0.1:8090": 2})
	reportProbes(t, ts.URL, "relay-1", map[string]float64{"127.0.0.1:9100": 3})
	// 给 relay 上报 10% CPU：edge->relay 边权应为 2+10=12。
	resp := post(t, ts.URL+"/report", `{"node":"relay-1","metrics":{"cpuPercent":10}}`)
	resp.Body.Close()

	var topo struct {
		NodeCount int `json:"nodeCount"`
		Edges     []struct {
			From   string  `json:"from"`
			To     string  `json:"to"`
			Weight float64 `json:"weight"`
			Probed bool    `json:"probed"`
		} `json:"edges"`
	}
	getJSON(t, ts.URL+"/topology", &topo)
	if topo.NodeCount != 3 {
		t.Fatalf("顶点数应为 3, got %d", topo.NodeCount)
	}
	weights := map[string]float64{}
	for _, e := range topo.Edges {
		if !e.Probed {
			t.Fatalf("有探测数据时不应出现合成边: %+v", e)
		}
		weights[e.From+"->"+e.To] = e.Weight
	}
	if weights["edge-1->relay-1"] != 12 || weights["relay-1->origin"] != 3 {
		t.Fatalf("边权异常（应含 CPU 惩罚）: %v", weights)
	}
}

// 最短路径：两条 relay 链路时，选全程代价最小的那条。
func TestShortestPathLowestLatency(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-fast", "127.0.0.1:8090")
	register(t, ts.URL, "relay", "relay-slow", "127.0.0.1:8091")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	reportProbes(t, ts.URL, "edge-1", map[string]float64{"127.0.0.1:8090": 1, "127.0.0.1:8091": 100})
	reportProbes(t, ts.URL, "relay-fast", map[string]float64{"127.0.0.1:9100": 1})
	reportProbes(t, ts.URL, "relay-slow", map[string]float64{"127.0.0.1:9100": 1})

	var path struct {
		Algorithm string  `json:"algorithm"`
		Cost      float64 `json:"cost"`
		Hops      []struct {
			Node string `json:"node"`
			Role string `json:"role"`
			Addr string `json:"addr"`
		} `json:"hops"`
	}
	getJSON(t, ts.URL+"/path?node=edge-1", &path)
	if path.Algorithm != "dijkstra" || len(path.Hops) != 3 {
		t.Fatalf("路径异常: %+v", path)
	}
	if path.Hops[0].Node != "edge-1" || path.Hops[1].Node != "relay-fast" || path.Hops[2].Node != "origin" {
		t.Fatalf("应走低时延链路 edge-1->relay-fast->origin, got %+v", path.Hops)
	}
	if path.Cost != 2 {
		t.Fatalf("全程代价应为 1+1=2, got %v", path.Cost)
	}

	// /route 带 node：首选上游应为低代价 relay，算法标记 shortest-path。
	var routeOut struct {
		Upstreams []string `json:"upstreams"`
		Algo      string   `json:"algo"`
	}
	getJSON(t, ts.URL+"/route?role=edge&node=edge-1", &routeOut)
	if routeOut.Algo != "shortest-path" || len(routeOut.Upstreams) != 2 || routeOut.Upstreams[0] != "127.0.0.1:8090" {
		t.Fatalf("按代价排序异常: %+v", routeOut)
	}
	// 不带 node：退回轮转。
	getJSON(t, ts.URL+"/route?role=edge", &routeOut)
	if routeOut.Algo != "round-robin" {
		t.Fatalf("无 node 参数应退回轮转, got %s", routeOut.Algo)
	}
}

// 负载惩罚：时延略高但空闲的 relay 应胜过时延低但高负载的 relay。
func TestLoadPenaltyAvoidsBusyNode(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-busy", "127.0.0.1:8090")
	register(t, ts.URL, "relay", "relay-idle", "127.0.0.1:8091")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	reportProbes(t, ts.URL, "edge-1", map[string]float64{"127.0.0.1:8090": 1, "127.0.0.1:8091": 10})
	reportProbes(t, ts.URL, "relay-busy", map[string]float64{"127.0.0.1:9100": 1})
	reportProbes(t, ts.URL, "relay-idle", map[string]float64{"127.0.0.1:9100": 1})
	resp := post(t, ts.URL+"/report", `{"node":"relay-busy","metrics":{"cpuPercent":90}}`)
	resp.Body.Close()

	var path struct {
		Hops []struct {
			Node string `json:"node"`
		} `json:"hops"`
	}
	getJSON(t, ts.URL+"/path?node=edge-1", &path)
	if len(path.Hops) != 3 || path.Hops[1].Node != "relay-idle" {
		t.Fatalf("应绕开高负载节点（1+90 > 10+0）, got %+v", path.Hops)
	}
}

// 无探测数据时按角色层级补合成边，路径依然可达。
func TestPathFallbackNoProbes(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-1", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")

	var path struct {
		Hops []struct {
			Node string `json:"node"`
		} `json:"hops"`
	}
	getJSON(t, ts.URL+"/path?node=edge-1", &path)
	if len(path.Hops) != 3 || path.Hops[1].Node != "relay-1" {
		t.Fatalf("无探测数据也应有三级兜底路径, got %+v", path.Hops)
	}
	var topo struct {
		Edges []struct {
			Probed bool `json:"probed"`
		} `json:"edges"`
	}
	getJSON(t, ts.URL+"/topology", &topo)
	for _, e := range topo.Edges {
		if e.Probed {
			t.Fatalf("无上报时不应有实测边: %+v", e)
		}
	}
}

// 没有健康源站时 /path 返回 404；未注册节点查询也 404。
func TestPathUnreachable(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "relay", "relay-1", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	for _, url := range []string{ts.URL + "/path?node=edge-1", ts.URL + "/path?node=ghost"} {
		r, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("期望 404, got %d (%s)", r.StatusCode, url)
		}
	}
}

// 探测失败（ok=false）不建实测边；兜底合成边仍保证可达。
func TestFailedProbeNoEdge(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-1", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	resp := post(t, ts.URL+"/report", `{"node":"edge-1","probes":[{"target":"127.0.0.1:8090","ok":false,"err":"connection refused"}]}`)
	resp.Body.Close()
	resp = post(t, ts.URL+"/report", `{"node":"relay-1","probes":[{"target":"127.0.0.1:9100","ok":true,"latencyMs":1}]}`)
	resp.Body.Close()

	var topo struct {
		Edges []struct {
			From   string `json:"from"`
			Probed bool   `json:"probed"`
		} `json:"edges"`
	}
	getJSON(t, ts.URL+"/topology", &topo)
	for _, e := range topo.Edges {
		if e.From == "edge-1" && e.Probed {
			t.Fatalf("失败探测不应建实测边: %+v", e)
		}
	}
	var path struct {
		Hops []struct {
			Node string `json:"node"`
		} `json:"hops"`
	}
	getJSON(t, ts.URL+"/path?node=edge-1", &path)
	if len(path.Hops) != 3 {
		t.Fatalf("兜底边应保证三级可达, got %+v", path.Hops)
	}
}

// 心跳超时的节点连同关联边一起从拓扑中消失。
func TestUnhealthyNodeDroppedFromTopology(t *testing.T) {
	ts, _ := newTestServer(t, 1)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-1", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	reportProbes(t, ts.URL, "edge-1", map[string]float64{"127.0.0.1:8090": 1})
	time.Sleep(1100 * time.Millisecond)

	var topo struct {
		NodeCount int `json:"nodeCount"`
		EdgeCount int `json:"edgeCount"`
	}
	getJSON(t, ts.URL+"/topology", &topo)
	if topo.NodeCount != 0 || topo.EdgeCount != 0 {
		t.Fatalf("超时节点与边应全部消失, got %+v", topo)
	}
	r, err := http.Get(ts.URL + "/path?node=edge-1")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("全部超时后 /path 应 404, got %d", r.StatusCode)
	}
}

// 多跳中转：edge-1 只探通了同角色 edge-2，最短路径应经 edge-2 中转而非高代价兜底直达。
func TestMultiHopPeerPath(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-1", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	register(t, ts.URL, "edge", "edge-2", "127.0.0.1:8082")
	reportProbes(t, ts.URL, "edge-1", map[string]float64{"127.0.0.1:8082": 1})
	reportProbes(t, ts.URL, "edge-2", map[string]float64{"127.0.0.1:8090": 1})
	reportProbes(t, ts.URL, "relay-1", map[string]float64{"127.0.0.1:9100": 1})

	var path struct {
		Cost float64 `json:"cost"`
		Hops []struct {
			Node string `json:"node"`
		} `json:"hops"`
	}
	getJSON(t, ts.URL+"/path?node=edge-1", &path)
	// 中转 1+1+1=3，优于兜底直达 50+1=51。
	if len(path.Hops) != 4 || path.Hops[1].Node != "edge-2" || path.Cost != 3 {
		t.Fatalf("应走 edge-1->edge-2->relay-1->origin 四跳, got %+v", path)
	}
}

// /path 的 from/to 参数形式：指定终点时算到该节点的最短路径。
func TestPathFromTo(t *testing.T) {
	ts, _ := newTestServer(t, 30)
	register(t, ts.URL, "origin", "origin", "127.0.0.1:9100")
	register(t, ts.URL, "relay", "relay-1", "127.0.0.1:8090")
	register(t, ts.URL, "edge", "edge-1", "127.0.0.1:8081")
	reportProbes(t, ts.URL, "edge-1", map[string]float64{"127.0.0.1:8090": 2})
	reportProbes(t, ts.URL, "relay-1", map[string]float64{"127.0.0.1:9100": 3})

	var path struct {
		From string  `json:"from"`
		To   string  `json:"to"`
		Cost float64 `json:"cost"`
		Hops []struct {
			Node string `json:"node"`
		} `json:"hops"`
	}
	getJSON(t, ts.URL+"/path?from=edge-1&to=relay-1", &path)
	if path.From != "edge-1" || path.To != "relay-1" || len(path.Hops) != 2 || path.Cost != 2 {
		t.Fatalf("指定终点路径异常: %+v", path)
	}
	// 源站自身到源站：单跳零代价。
	getJSON(t, ts.URL+"/path?node=origin", &path)
	if len(path.Hops) != 1 || path.Cost != 0 {
		t.Fatalf("源站自身路径应为单跳零代价, got %+v", path)
	}
}
