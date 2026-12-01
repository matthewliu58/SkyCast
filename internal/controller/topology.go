package controller

import (
	"container/heap"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// 本文件实现控制面的拓扑图构建与最短路径调度：
//
//   - 顶点 = 心跳 TTL 内的健康注册节点（edge/relay/origin）
//   - 有向边 = 节点上报的成功探测（from -> target），权重 = 链路时延 + 目标节点负载惩罚
//   - 兜底边 = 节点对上游角色没有任何成功探测时，按角色层级补合成边，
//     保证只要健康链路存在就一定能算出路径
//   - 调度 = Dijkstra 最短路径，终点为代价最小的健康 origin

const (
	// fallbackWeight 合成边的基础权重（毫秒当量）：没有探测数据的链路
	// 视为"未验证"，代价高于任何实测低时延链路，但仍可通行。
	fallbackWeight = 50.0
	// minLatency 实测时延下限：本机回环探测可能接近 0ms，
	// 抬高下限避免零权边，同时保留负载惩罚的区分度。
	minLatency = 0.1
)

// graphEdge 是拓扑图中的一条有向边。
type graphEdge struct {
	From      string  `json:"from"`
	To        string  `json:"to"`
	LatencyMs float64 `json:"latencyMs"` // 实测时延；合成边为 0
	Weight    float64 `json:"weight"`    // 调度权重 = 时延 + 负载惩罚
	Probed    bool    `json:"probed"`    // true=实测边，false=按层级补的合成边
}

// topoNode 是 /topology 输出里的顶点。
type topoNode struct {
	Node    string   `json:"node"`
	Role    string   `json:"role"`
	Addr    string   `json:"addr"`
	Metrics *Metrics `json:"metrics,omitempty"`
}

// graph 是一次调度计算用的拓扑快照（调用方须持锁构建）。
type graph struct {
	nodes map[string]*nodeEntry
	adj   map[string][]graphEdge
	edges []graphEdge
}

// edgeWeight 计算 from->to 的调度权重：实测时延 + 目标节点 CPU 负载惩罚。
// 每 1% CPU 占用折算 1ms 当量，让高负载节点即使时延低也会被绕行。
func edgeWeight(latencyMs float64, target *nodeEntry) float64 {
	w := math.Max(latencyMs, minLatency)
	if target.Metrics != nil {
		w += target.Metrics.CPUPercent
	}
	return w
}

// buildGraphLocked 由注册表 + 探测矩阵 + 指标构建拓扑快照（调用方须持锁）。
func (s *Server) buildGraphLocked(now time.Time) *graph {
	g := &graph{
		nodes: make(map[string]*nodeEntry),
		adj:   make(map[string][]graphEdge),
	}
	addrToNode := make(map[string]string)
	for name, n := range s.nodes {
		if now.Sub(n.LastSeen) > time.Duration(s.cfg.HeartbeatTTL)*time.Second {
			continue
		}
		g.nodes[name] = n
		addrToNode[n.Addr] = name
	}

	// 实测边：成功探测且两端都是健康节点。
	for from, targets := range s.probes {
		if _, ok := g.nodes[from]; !ok {
			continue
		}
		for addr, p := range targets {
			to, ok := addrToNode[addr]
			if !ok || to == from || !p.OK {
				continue
			}
			lat := p.LatencyMs
			e := graphEdge{From: from, To: to, LatencyMs: lat, Weight: edgeWeight(lat, g.nodes[to]), Probed: true}
			g.adj[from] = append(g.adj[from], e)
			g.edges = append(g.edges, e)
		}
	}

	// 兜底合成边：对上游角色没有任何成功探测时，按 edge->relay->origin 层级补齐。
	for name, n := range g.nodes {
		up := upstreamRole(n.Role)
		if up == "" {
			continue
		}
		hasProbed := false
		for _, e := range g.adj[name] {
			if g.nodes[e.To].Role == up {
				hasProbed = true
				break
			}
		}
		if hasProbed {
			continue
		}
		for _, u := range s.healthyLocked(up, now) {
			e := graphEdge{From: name, To: u.Node, Weight: fallbackWeight + loadPenalty(u), Probed: false}
			g.adj[name] = append(g.adj[name], e)
			g.edges = append(g.edges, e)
		}
	}

	sort.Slice(g.edges, func(i, j int) bool {
		if g.edges[i].From != g.edges[j].From {
			return g.edges[i].From < g.edges[j].From
		}
		return g.edges[i].To < g.edges[j].To
	})
	return g
}

// loadPenalty 是目标节点的 CPU 负载惩罚（无指标时为 0）。
func loadPenalty(n *nodeEntry) float64 {
	if n.Metrics != nil {
		return n.Metrics.CPUPercent
	}
	return 0
}

// ---------------------------------------------------------------- Dijkstra

type pathItem struct {
	node string
	cost float64
}

type pathQueue []pathItem

func (q pathQueue) Len() int           { return len(q) }
func (q pathQueue) Less(i, j int) bool { return q[i].cost < q[j].cost }
func (q pathQueue) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *pathQueue) Push(x any)        { *q = append(*q, x.(pathItem)) }
func (q *pathQueue) Pop() any          { old := *q; n := len(old); x := old[n-1]; *q = old[:n-1]; return x }

// shortestPathLocked 以 from 为源点跑 Dijkstra，返回到各节点的最小代价与路径。
// 图规模小（几十节点），用标准库 container/heap 即可。
func (g *graph) shortestPathLocked(from string) (dist map[string]float64, prev map[string]string) {
	dist = map[string]float64{from: 0}
	prev = make(map[string]string)
	pq := &pathQueue{{node: from, cost: 0}}
	heap.Init(pq)
	for pq.Len() > 0 {
		cur := heap.Pop(pq).(pathItem)
		if cur.cost > dist[cur.node] {
			continue // 过期堆项
		}
		for _, e := range g.adj[cur.node] {
			nd := cur.cost + e.Weight
			if d, ok := dist[e.To]; !ok || nd < d {
				dist[e.To] = nd
				prev[e.To] = cur.node
				heap.Push(pq, pathItem{node: e.To, cost: nd})
			}
		}
	}
	return dist, prev
}

// pathHop 是路径上的一跳。
type pathHop struct {
	Node string `json:"node"`
	Role string `json:"role"`
	Addr string `json:"addr"`
}

// pathResult 是一次最短路径计算的结果。
type pathResult struct {
	Hops []pathHop
	Cost float64
}

// pathToOriginLocked 求 from 到"代价最小的健康 origin"的最短路径。
// from 本身是 origin 时路径只有自己、代价 0。
func (g *graph) pathToOriginLocked(from string) (pathResult, bool) {
	if n, ok := g.nodes[from]; ok && n.Role == "origin" {
		return pathResult{Hops: []pathHop{{Node: from, Role: "origin", Addr: n.Addr}}, Cost: 0}, true
	}
	dist, prev := g.shortestPathLocked(from)
	best, bestCost := "", math.Inf(1)
	for name, n := range g.nodes {
		if n.Role != "origin" {
			continue
		}
		if d, ok := dist[name]; ok && d < bestCost {
			best, bestCost = name, d
		}
	}
	if best == "" {
		return pathResult{}, false
	}
	var hops []pathHop
	for cur := best; ; cur = prev[cur] {
		n := g.nodes[cur]
		hops = append([]pathHop{{Node: cur, Role: n.Role, Addr: n.Addr}}, hops...)
		if cur == from {
			break
		}
	}
	return pathResult{Hops: hops, Cost: bestCost}, true
}

// ---------------------------------------------------------------- HTTP 接口

// handleTopology 输出当前拓扑图：健康顶点 + 带权有向边（实测/合成）。
func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	now := time.Now()
	s.mu.Lock()
	g := s.buildGraphLocked(now)
	nodes := make([]topoNode, 0, len(g.nodes))
	for _, n := range g.nodes {
		nodes = append(nodes, topoNode{Node: n.Node, Role: n.Role, Addr: n.Addr, Metrics: n.Metrics})
	}
	edges := g.edges
	s.mu.Unlock()
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Node < nodes[j].Node })
	s.writeJSON(w, trace, http.StatusOK, map[string]any{
		"nodes": nodes, "edges": edges,
		"nodeCount": len(nodes), "edgeCount": len(edges),
	})
}

// handlePath 计算某节点到最近健康源站的最短路径。
// GET /path?node=名 或 /path?from=名[&to=源站名]
func (s *Server) handlePath(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	from := strings.TrimSpace(r.URL.Query().Get("node"))
	if from == "" {
		from = strings.TrimSpace(r.URL.Query().Get("from"))
	}
	to := strings.TrimSpace(r.URL.Query().Get("to"))

	s.mu.Lock()
	_, ok := s.nodes[from]
	if !ok {
		s.mu.Unlock()
		s.writeError(w, trace, http.StatusNotFound, "节点未注册: "+from)
		return
	}
	g := s.buildGraphLocked(time.Now())
	var res pathResult
	found := false
	if to != "" {
		if _, ok := g.nodes[to]; ok {
			dist, prev := g.shortestPathLocked(from)
			if d, ok := dist[to]; ok {
				var hops []pathHop
				for cur := to; ; cur = prev[cur] {
					n := g.nodes[cur]
					hops = append([]pathHop{{Node: cur, Role: n.Role, Addr: n.Addr}}, hops...)
					if cur == from {
						break
					}
				}
				res, found = pathResult{Hops: hops, Cost: d}, true
			}
		}
	} else {
		res, found = g.pathToOriginLocked(from)
	}
	s.mu.Unlock()

	if !found {
		s.writeError(w, trace, http.StatusNotFound, "没有可达源站的路径（上游全部不健康或探测失败）")
		return
	}
	s.log.Info("最短路径调度", "trace", trace, "from", from, "to", res.Hops[len(res.Hops)-1].Node,
		"cost", res.Cost, "hops", len(res.Hops))
	s.writeJSON(w, trace, http.StatusOK, map[string]any{
		"from": from, "to": res.Hops[len(res.Hops)-1].Node,
		"algorithm": "dijkstra", "cost": res.Cost, "hops": res.Hops,
	})
}

// routeByCostLocked 按"经由该上游到源站的全程最短代价"给候选上游排序。
// 调用方须持锁；返回排序后的地址列表与算法名。
func (s *Server) routeByCostLocked(from string, healthy []*nodeEntry, now time.Time) ([]string, string) {
	g := s.buildGraphLocked(now)
	type cand struct {
		addr string
		cost float64
	}
	var cands []cand
	for _, u := range healthy {
		w, ok := g.edgeWeightBetween(from, u.Node)
		if !ok {
			// 没有实测边：用合成边权重参与排序，不剔除候选。
			w = fallbackWeight + loadPenalty(u)
		}
		via, ok := g.pathToOriginLocked(u.Node)
		if !ok {
			continue
		}
		cands = append(cands, cand{addr: u.Addr, cost: w + via.Cost})
	}
	if len(cands) == 0 {
		return nil, ""
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].cost != cands[j].cost {
			return cands[i].cost < cands[j].cost
		}
		return cands[i].addr < cands[j].addr
	})
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.addr)
	}
	return out, "shortest-path"
}

// edgeWeightBetween 查 from->to 的边权；无边返回 false。
func (g *graph) edgeWeightBetween(from, to string) (float64, bool) {
	for _, e := range g.adj[from] {
		if e.To == to {
			return e.Weight, true
		}
	}
	return 0, false
}
