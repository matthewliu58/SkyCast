package cache

import "container/list"

// lruPolicy 是最久未使用淘汰：链表前端最新，尾端最旧。
type lruPolicy struct {
	ll    *list.List
	byKey map[string]*list.Element
}

func newLRU() *lruPolicy {
	return &lruPolicy{ll: list.New(), byKey: make(map[string]*list.Element)}
}

func (p *lruPolicy) Name() string { return "lru" }

func (p *lruPolicy) OnInsert(e *Entry) {
	if el, ok := p.byKey[e.Key]; ok {
		el.Value = e
		p.ll.MoveToFront(el)
		return
	}
	p.byKey[e.Key] = p.ll.PushFront(e)
}

func (p *lruPolicy) OnAccess(e *Entry) {
	if el, ok := p.byKey[e.Key]; ok {
		el.Value = e
		p.ll.MoveToFront(el)
		return
	}
	p.byKey[e.Key] = p.ll.PushFront(e)
}

func (p *lruPolicy) OnRemove(e *Entry) {
	if el, ok := p.byKey[e.Key]; ok {
		p.ll.Remove(el)
		delete(p.byKey, e.Key)
	}
}

func (p *lruPolicy) Victim() *Entry {
	el := p.ll.Back()
	if el == nil {
		return nil
	}
	p.ll.Remove(el)
	e := el.Value.(*Entry)
	delete(p.byKey, e.Key)
	return e
}

func (p *lruPolicy) Len() int { return p.ll.Len() }
