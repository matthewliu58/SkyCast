package controller

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Metrics 是节点上报的基础运行指标。
type Metrics struct {
	CPUPercent   float64 `json:"cpuPercent"`   // 进程 CPU 占用（0~100，按全部核归一）
	NumCPU       int     `json:"numCPU"`       // 逻辑核数
	MemAlloc     uint64  `json:"memAlloc"`     // 进程堆内存（字节）
	MemSys       uint64  `json:"memSys"`       // 进程向 OS 申请的内存（字节）
	HostMemTotal uint64  `json:"hostMemTotal"` // 主机物理内存总量（字节，取不到为 0）
	Goroutines   int     `json:"goroutines"`
	UptimeSec    int64   `json:"uptimeSec"`
}

// ProbeResult 是节点执行一次探测的结果。
type ProbeResult struct {
	Target    string    `json:"target"` // 被探测节点 IP:port
	OK        bool      `json:"ok"`
	LatencyMs float64   `json:"latencyMs"`
	Err       string    `json:"err,omitempty"`
	At        time.Time `json:"at"`
}

// probeTask 是下发给节点的一条探测任务。
type probeTask struct {
	Target string `json:"target"` // IP:port
	URL    string `json:"url"`    // 探测地址（/healthz）
}

type reportReq struct {
	Node    string        `json:"node"`
	Metrics *Metrics      `json:"metrics"`
	Probes  []ProbeResult `json:"probes"`
}

// handleReport 接收节点上报：基础指标 + 探测结果，兼作心跳续约。
func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	if r.Method != http.MethodPost {
		s.writeError(w, trace, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	var req reportReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		s.writeError(w, trace, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	name := strings.TrimSpace(req.Node)
	now := time.Now()

	s.mu.Lock()
	entry, ok := s.nodes[name]
	if ok {
		entry.LastSeen = now
		if req.Metrics != nil {
			entry.Metrics = req.Metrics
		}
		if len(req.Probes) > 0 {
			if s.probes[name] == nil {
				s.probes[name] = make(map[string]ProbeResult)
			}
			for _, p := range req.Probes {
				if p.Target == "" {
					continue
				}
				if p.At.IsZero() {
					p.At = now
				}
				s.probes[name][p.Target] = p
			}
		}
	}
	s.mu.Unlock()
	if !ok {
		s.writeError(w, trace, http.StatusNotFound, "节点未注册，请先 POST /register")
		return
	}
	s.log.Info("节点上报", "trace", trace, "node", name,
		"probes", len(req.Probes), "hasMetrics", req.Metrics != nil)
	s.writeJSON(w, trace, http.StatusOK, map[string]any{"ok": true, "ttl": s.cfg.HeartbeatTTL})
}

// handleTasks 下发探测任务：探测上游角色全部健康节点 + 同角色对等节点。
// edge -> 所有 relay + 其他 edge；relay -> 所有源站 + 其他 relay；origin -> 其他源站。
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	name := strings.TrimSpace(r.URL.Query().Get("node"))
	now := time.Now()

	s.mu.Lock()
	entry, ok := s.nodes[name]
	var tasks []probeTask
	if ok {
		seen := make(map[string]bool)
		add := func(list []*nodeEntry) {
			for _, n := range list {
				if n.Node == name || seen[n.Addr] {
					continue
				}
				seen[n.Addr] = true
				tasks = append(tasks, probeTask{Target: n.Addr, URL: "http://" + n.Addr + "/healthz"})
			}
		}
		if up := upstreamRole(entry.Role); up != "" {
			add(s.healthyLocked(up, now))
		}
		add(s.healthyLocked(entry.Role, now))
	}
	s.mu.Unlock()
	if !ok {
		s.writeError(w, trace, http.StatusNotFound, "节点未注册: "+name)
		return
	}
	s.writeJSON(w, trace, http.StatusOK, map[string]any{
		"node": name, "tasks": tasks, "count": len(tasks), "interval": s.cfg.ProbeInterval,
	})
}

// handleProbes 查询最新探测矩阵：谁探测了谁、通不通、时延多少。
func (s *Server) handleProbes(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	from := r.URL.Query().Get("node")
	s.mu.Lock()
	type row struct {
		From string `json:"from"`
		ProbeResult
	}
	var rows []row
	for name, targets := range s.probes {
		if from != "" && name != from {
			continue
		}
		for _, p := range targets {
			rows = append(rows, row{From: name, ProbeResult: p})
		}
	}
	s.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].From != rows[j].From {
			return rows[i].From < rows[j].From
		}
		return rows[i].Target < rows[j].Target
	})
	s.writeJSON(w, trace, http.StatusOK, map[string]any{"count": len(rows), "probes": rows})
}
