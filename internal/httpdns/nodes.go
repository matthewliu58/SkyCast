package httpdns

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
)

// NodeHealth 是节点健康状态的只读快照，供调度与调试接口使用。
type NodeHealth struct {
	Name      string    `json:"name"`
	IP        string    `json:"ip"`
	Region    string    `json:"region"`
	ISP       string    `json:"isp"`
	Weight    int       `json:"weight"`
	Healthy   bool      `json:"healthy"`
	Failures  int       `json:"failures"`
	Inflight  int       `json:"inflight"`
	LastError string    `json:"lastError,omitempty"`
	LastCheck time.Time `json:"lastCheck"`
}

type nodeState struct {
	cfg       config.Node
	healthy   bool
	failures  int
	successes int
	inflight  int
	lastErr   string
	lastCheck time.Time
}

// Registry 维护边缘节点列表、健康状态，并按区域 + 权重给出应答。
type Registry struct {
	mu             sync.Mutex
	nodes          []*nodeState
	client         *http.Client
	log            *slog.Logger
	rnd            *rand.Rand
	unhealthyAfter int
	healthyAfter   int
}

// NewRegistry 构造节点注册表。启动时所有节点默认健康，
// 避免健康探测结果出来之前出现"全网无应答"。
func NewRegistry(nodes []config.Node, unhealthyAfter, healthyAfter int, logger *slog.Logger) *Registry {
	if unhealthyAfter <= 0 {
		unhealthyAfter = 3
	}
	if healthyAfter <= 0 {
		healthyAfter = 1
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	states := make([]*nodeState, 0, len(nodes))
	for _, n := range nodes {
		states = append(states, &nodeState{cfg: n, healthy: true})
	}
	return &Registry{
		nodes:          states,
		client:         &http.Client{Timeout: 5 * time.Second},
		log:            logger,
		rnd:            rand.New(rand.NewSource(time.Now().UnixNano())),
		unhealthyAfter: unhealthyAfter,
		healthyAfter:   healthyAfter,
	}
}

// Start 先同步做一轮探测，然后按 interval 周期探测，直到 ctx 结束。
func (r *Registry) Start(ctx context.Context, cfg config.HealthConfig) {
	interval := cfg.Interval.Std()
	if interval <= 0 {
		interval = 10 * time.Second
	}
	timeout := cfg.Timeout.Std()
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	r.checkAll(ctx, timeout)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.checkAll(ctx, timeout)
			}
		}
	}()
}

func (r *Registry) checkAll(ctx context.Context, timeout time.Duration) {
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	r.mu.Lock()
	nodes := append([]*nodeState(nil), r.nodes...)
	r.mu.Unlock()
	for _, ns := range nodes {
		if ns.cfg.HealthURL == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(ns *nodeState) {
			defer wg.Done()
			defer func() { <-sem }()
			r.probe(ctx, ns, timeout)
		}(ns)
	}
	wg.Wait()
}

func (r *Registry) probe(parent context.Context, ns *nodeState, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ns.cfg.HealthURL, nil)
	if err != nil {
		r.record(ns, false, 0, err.Error())
		return
	}
	resp, err := r.client.Do(req)
	if err != nil {
		r.record(ns, false, 0, err.Error())
		return
	}
	defer resp.Body.Close()
	inflight := 0
	if resp.StatusCode/100 == 2 {
		var payload struct {
			Inflight int `json:"inflight"`
		}
		if derr := json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&payload); derr == nil {
			inflight = payload.Inflight
		}
		r.record(ns, true, inflight, "")
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	r.record(ns, false, 0, resp.Status)
}

func (r *Registry) record(ns *nodeState, ok bool, inflight int, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ns.lastCheck = time.Now()
	ns.inflight = inflight
	if ok {
		ns.successes++
		ns.failures = 0
		ns.lastErr = ""
		if ns.successes >= r.healthyAfter {
			if !ns.healthy {
				r.log.Info("节点恢复健康", "node", ns.cfg.Name, "ip", ns.cfg.IP)
			}
			ns.healthy = true
		}
		return
	}
	ns.failures++
	ns.successes = 0
	ns.lastErr = errMsg
	if ns.failures >= r.unhealthyAfter && ns.healthy {
		r.log.Warn("节点判定为不健康", "node", ns.cfg.Name, "ip", ns.cfg.IP, "err", errMsg)
		ns.healthy = false
	}
}

// SetHealthy 供测试注入健康状态。
func (r *Registry) SetHealthy(name string, healthy bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ns := range r.nodes {
		if ns.cfg.Name == name {
			ns.healthy = healthy
			ns.failures = 0
			ns.successes = 0
		}
	}
}

// Pick 选择最多 max 个节点：优先健康节点，其次优先同区域，最后按权重随机。
func (r *Registry) Pick(region string, max int) []NodeHealth {
	if max <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	var same, other []*nodeState
	for _, ns := range r.nodes {
		if !ns.healthy {
			continue
		}
		if region != "" && ns.cfg.Region == region {
			same = append(same, ns)
			continue
		}
		other = append(other, ns)
	}
	pool := same
	if len(pool) == 0 {
		pool = other
	}
	if len(pool) == 0 {
		// 所有节点都不健康：降级返回全部节点，尽量保持可用性。
		pool = r.nodes
		r.log.Warn("所有节点均不健康，降级调度", "region", region)
	}

	picked := r.weightedSample(pool, max)
	out := make([]NodeHealth, 0, len(picked))
	for _, ns := range picked {
		out = append(out, NodeHealth{
			Name:      ns.cfg.Name,
			IP:        ns.cfg.IP,
			Region:    ns.cfg.Region,
			ISP:       ns.cfg.ISP,
			Weight:    ns.cfg.Weight,
			Healthy:   ns.healthy,
			Failures:  ns.failures,
			Inflight:  ns.inflight,
			LastError: ns.lastErr,
			LastCheck: ns.lastCheck,
		})
	}
	return out
}

// weightedSample 按权重无放回抽样，返回最多 n 个节点。
func (r *Registry) weightedSample(pool []*nodeState, n int) []*nodeState {
	remaining := append([]*nodeState(nil), pool...)
	if n > len(remaining) {
		n = len(remaining)
	}
	picked := make([]*nodeState, 0, n)
	for len(picked) < n {
		total := 0
		for _, ns := range remaining {
			total += weightOf(ns)
		}
		draw := r.rnd.Intn(total)
		idx := 0
		for i, ns := range remaining {
			draw -= weightOf(ns)
			if draw < 0 {
				idx = i
				break
			}
		}
		picked = append(picked, remaining[idx])
		remaining = append(remaining[:idx], remaining[idx+1:]...)
	}
	return picked
}

func weightOf(ns *nodeState) int {
	if ns.cfg.Weight > 0 {
		return ns.cfg.Weight
	}
	return 1
}

// Snapshot 返回全部节点状态（调试用），按区域与权重排序。
func (r *Registry) Snapshot() []NodeHealth {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]NodeHealth, 0, len(r.nodes))
	for _, ns := range r.nodes {
		out = append(out, NodeHealth{
			Name:      ns.cfg.Name,
			IP:        ns.cfg.IP,
			Region:    ns.cfg.Region,
			ISP:       ns.cfg.ISP,
			Weight:    ns.cfg.Weight,
			Healthy:   ns.healthy,
			Failures:  ns.failures,
			Inflight:  ns.inflight,
			LastError: ns.lastErr,
			LastCheck: ns.lastCheck,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Region != out[j].Region {
			return out[i].Region < out[j].Region
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Nodes 返回按配置顺序排列的节点（供 GeoDNS 生成器复用）。
func (r *Registry) Nodes() []config.Node {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]config.Node, 0, len(r.nodes))
	for _, ns := range r.nodes {
		out = append(out, ns.cfg)
	}
	return out
}
