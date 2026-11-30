package cache

import "fmt"

// Policy 决定容量不足时的淘汰顺序。
//
// 约定：所有方法都由 Store 在持有自身互斥锁的情况下调用，
// 因此实现内部无需再加锁，也不允许回调 Store。
type Policy interface {
	// Name 返回策略名称。
	Name() string
	// OnInsert 在对象进入索引后调用。
	OnInsert(e *Entry)
	// OnAccess 在命中时调用，用于刷新淘汰顺序。
	OnAccess(e *Entry)
	// OnRemove 在对象被动移除（过期、显式删除）后调用。
	OnRemove(e *Entry)
	// Victim 弹出一个应淘汰的对象；没有候选时返回 nil。
	Victim() *Entry
	// Len 返回策略当前管理对象数量。
	Len() int
}

// NewPolicy 按名称构造淘汰策略。
func NewPolicy(name string) (Policy, error) {
	switch name {
	case "", "lru":
		return newLRU(), nil
	case "lfu":
		return newLFU(), nil
	default:
		return nil, fmt.Errorf("cache: 未知淘汰策略 %q（可选 lru、lfu）", name)
	}
}
