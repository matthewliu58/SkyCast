package edge

import "sync"

// flight 表示某个缓存 key 正在进行中的一次回源填充。
type flight struct {
	done chan struct{}
	err  error
	once sync.Once
}

func (f *flight) finish(err error) {
	f.once.Do(func() {
		f.err = err
		close(f.done)
	})
}

// flightGroup 做"同 key 回源合并"：并发请求同一个对象时只有一个请求真正回源，
// 其余请求等待填充完成后直接读缓存，避免源站被瞬时打爆。
type flightGroup struct {
	mu sync.Mutex
	m  map[string]*flight
}

func newFlightGroup() *flightGroup {
	return &flightGroup{m: make(map[string]*flight)}
}

// start 获取 key 对应的填充任务。leader 为 true 时调用方负责回源，
// 并且必须调用 finish 通知等待者，否则跟随者会一直阻塞。
func (g *flightGroup) start(key string) (f *flight, leader bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if cur, ok := g.m[key]; ok {
		return cur, false
	}
	f = &flight{done: make(chan struct{})}
	g.m[key] = f
	return f, true
}

// finish 结束一次填充并唤醒所有等待者。
func (g *flightGroup) finish(key string, f *flight, err error) {
	g.mu.Lock()
	if cur, ok := g.m[key]; ok && cur == f {
		delete(g.m, key)
	}
	g.mu.Unlock()
	f.finish(err)
}

// inflight 返回当前正在进行回源的 key 数量。
func (g *flightGroup) inflight() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.m)
}
