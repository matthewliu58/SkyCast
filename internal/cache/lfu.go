package cache

import "container/list"

// lfuEntry 记录单个对象的访问频次以及在所属频次桶中的位置。
type lfuEntry struct {
	entry *Entry
	freq  uint64
	el    *list.Element
}

// lfuPolicy 是最少使用频率淘汰，O(1) 完成访问与淘汰。
//
// 同一频次桶内部按 LRU 排序，因此"访问次数相同"时优先淘汰最久未用的，
// 避免纯 LFU 的缓存污染问题。
type lfuPolicy struct {
	elems   map[string]*lfuEntry
	buckets map[uint64]*list.List
	min     uint64
	n       int
}

func newLFU() *lfuPolicy {
	return &lfuPolicy{
		elems:   make(map[string]*lfuEntry),
		buckets: make(map[uint64]*list.List),
	}
}

func (p *lfuPolicy) Name() string { return "lfu" }

func (p *lfuPolicy) bucket(freq uint64) *list.List {
	ll, ok := p.buckets[freq]
	if !ok {
		ll = list.New()
		p.buckets[freq] = ll
	}
	return ll
}

func (p *lfuPolicy) OnInsert(e *Entry) {
	if exist, ok := p.elems[e.Key]; ok {
		exist.entry = e
		return
	}
	ll := p.bucket(1)
	le := &lfuEntry{entry: e, freq: 1}
	le.el = ll.PushFront(le)
	p.elems[e.Key] = le
	p.min = 1
	p.n++
}

func (p *lfuPolicy) OnAccess(e *Entry) {
	le, ok := p.elems[e.Key]
	if !ok {
		p.OnInsert(e)
		return
	}
	le.entry = e
	cur := p.bucket(le.freq)
	cur.Remove(le.el)
	if cur.Len() == 0 {
		delete(p.buckets, le.freq)
		if p.min == le.freq {
			p.min = le.freq + 1
		}
	}
	le.freq++
	le.el = p.bucket(le.freq).PushFront(le)
	if le.freq < p.min {
		p.min = le.freq
	}
}

func (p *lfuPolicy) OnRemove(e *Entry) {
	le, ok := p.elems[e.Key]
	if !ok {
		return
	}
	if ll, ok := p.buckets[le.freq]; ok {
		ll.Remove(le.el)
		if ll.Len() == 0 {
			delete(p.buckets, le.freq)
		}
	}
	delete(p.elems, e.Key)
	p.n--
	p.advanceMin()
}

func (p *lfuPolicy) Victim() *Entry {
	if p.n == 0 {
		return nil
	}
	p.advanceMin()
	ll, ok := p.buckets[p.min]
	if !ok || ll.Len() == 0 {
		return nil
	}
	el := ll.Back()
	ll.Remove(el)
	le := el.Value.(*lfuEntry)
	delete(p.elems, le.entry.Key)
	p.n--
	if ll.Len() == 0 {
		delete(p.buckets, p.min)
	}
	return le.entry
}

func (p *lfuPolicy) Len() int { return p.n }

// advanceMin 修正 min 指向的空桶。
func (p *lfuPolicy) advanceMin() {
	if ll, ok := p.buckets[p.min]; ok && ll.Len() > 0 {
		return
	}
	for f := p.min + 1; ; f++ {
		if ll, ok := p.buckets[f]; ok && ll.Len() > 0 {
			p.min = f
			return
		}
		if f > p.min+1<<20 {
			// 兜底：极端情况下线性扫描太远则全量扫描一次。
			var smallest uint64
			found := false
			for freq, b := range p.buckets {
				if b.Len() == 0 {
					continue
				}
				if !found || freq < smallest {
					smallest, found = freq, true
				}
			}
			if found {
				p.min = smallest
			}
			return
		}
	}
}
