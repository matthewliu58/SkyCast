package cache

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestStore(t *testing.T, maxBytes int64, policy string) *Store {
	t.Helper()
	s, err := Open(Options{
		Dir:        t.TempDir(),
		MaxBytes:   maxBytes,
		Policy:     policy,
		SweepEvery: time.Hour,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustPut(t *testing.T, s *Store, key, data string, ttl time.Duration) Item {
	t.Helper()
	item, err := s.Put(key, strings.NewReader(data), Meta{ContentType: "video/mp4", TTL: ttl})
	if err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	return item
}

func mustRead(t *testing.T, s *Store, key string) string {
	t.Helper()
	f, err := s.Open(key)
	if err != nil {
		t.Fatalf("Open(%s): %v", key, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("读取 %s: %v", key, err)
	}
	return string(b)
}

func TestLRUEvictsLeastRecentlyUsed(t *testing.T) {
	s := newTestStore(t, 25, "lru")
	mustPut(t, s, "a", strings.Repeat("a", 10), 0)
	mustPut(t, s, "b", strings.Repeat("b", 10), 0)

	// 访问 a，使 b 成为最久未使用的对象。
	if got := mustRead(t, s, "a"); got != strings.Repeat("a", 10) {
		t.Fatalf("a 内容错误: %q", got)
	}
	mustPut(t, s, "c", strings.Repeat("c", 10), 0)

	if s.Has("b") {
		t.Fatal("LRU 应淘汰最久未使用的 b")
	}
	if !s.Has("a") || !s.Has("c") {
		t.Fatal("a 与 c 应保留")
	}
	st := s.Stats()
	if st.Evictions != 1 {
		t.Fatalf("淘汰次数 = %d, 期望 1", st.Evictions)
	}
	if st.UsedBytes != 20 {
		t.Fatalf("已用空间 = %d, 期望 20", st.UsedBytes)
	}
	// 被淘汰对象的磁盘文件必须删除。
	if _, err := os.Stat(s.dataPath("b")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("b 的数据文件应被删除, err=%v", err)
	}
}

func TestLFUEvictsLeastFrequentlyUsed(t *testing.T) {
	s := newTestStore(t, 25, "lfu")
	mustPut(t, s, "hot", strings.Repeat("h", 10), 0)
	mustPut(t, s, "cold", strings.Repeat("c", 10), 0)

	// hot 被访问多次，频次高于 cold。
	for i := 0; i < 3; i++ {
		mustRead(t, s, "hot")
	}
	mustPut(t, s, "new", strings.Repeat("n", 10), 0)

	if s.Has("cold") {
		t.Fatal("LFU 应淘汰访问频次最低的 cold")
	}
	if !s.Has("hot") || !s.Has("new") {
		t.Fatal("hot 与 new 应保留")
	}
}

func TestTTLExpiry(t *testing.T) {
	s := newTestStore(t, 1024, "lru")
	mustPut(t, s, "seg", "payload", 50*time.Millisecond)

	if _, err := s.Open("seg"); err != nil {
		t.Fatalf("TTL 未到期时应命中: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	if _, err := s.Open("seg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TTL 到期后应未命中, err=%v", err)
	}
	if s.Has("seg") {
		t.Fatal("过期对象应已从索引移除")
	}
	if _, err := os.Stat(s.dataPath("seg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("过期对象的数据文件应被删除, err=%v", err)
	}
	if st := s.Stats(); st.Expired == 0 {
		t.Fatal("expired 计数应大于 0")
	}
}

func TestSweepRemovesExpired(t *testing.T) {
	s := newTestStore(t, 1024, "lru")
	mustPut(t, s, "x", "x", 20*time.Millisecond)
	mustPut(t, s, "y", "y", 0)
	time.Sleep(40 * time.Millisecond)

	if n := s.Sweep(); n != 1 {
		t.Fatalf("Sweep 清理数 = %d, 期望 1", n)
	}
	if !s.Has("y") {
		t.Fatal("无 TTL 的对象不应被清理")
	}
}

func TestRejectObjectLargerThanCapacity(t *testing.T) {
	s := newTestStore(t, 10, "lru")
	_, err := s.Put("big", strings.NewReader(strings.Repeat("x", 20)), Meta{})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("期望 ErrTooLarge, 实际 %v", err)
	}
	if s.Has("big") {
		t.Fatal("超大对象不应进入缓存")
	}
	st := s.Stats()
	if st.Rejected != 1 || st.UsedBytes != 0 {
		t.Fatalf("rejected=%d used=%d, 期望 rejected=1 used=0", st.Rejected, st.UsedBytes)
	}
	// 临时文件不应残留。
	entries, err := os.ReadDir(filepath.Join(s.dir, tmpDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("临时目录应清空，实际残留 %d 个文件", len(entries))
	}
}

func TestAbortLeavesNothing(t *testing.T) {
	s := newTestStore(t, 1024, "lru")
	w, err := s.NewWriter("k", Meta{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	w.Abort()

	if s.Has("k") {
		t.Fatal("Abort 后对象不应进入索引")
	}
	entries, err := os.ReadDir(filepath.Join(s.dir, tmpDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("Abort 后临时文件应删除，实际残留 %d 个", len(entries))
	}
}

func TestReopenRestoresIndex(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Dir: dir, MaxBytes: 1024, Policy: "lru", SweepEvery: time.Hour}
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, "persist", "hello-skycast", 0)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := mustRead(t, reopened, "persist"); got != "hello-skycast" {
		t.Fatalf("重启后内容 = %q", got)
	}
	if st := reopened.Stats(); st.Items != 1 || st.UsedBytes != 13 {
		t.Fatalf("重启后索引 = %+v", st)
	}
}

func TestReopenDropsBrokenMeta(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Dir: dir, MaxBytes: 1 << 20, Policy: "lru", SweepEvery: time.Hour}
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, "broken", "data", 0)
	// 模拟数据文件被外部删除。
	if err := os.Remove(s.dataPath("broken")); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	reopened, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Has("broken") {
		t.Fatal("数据文件缺失的对象应在重启时被丢弃")
	}
}

func TestConcurrentAccessKeepsCapacity(t *testing.T) {
	s := newTestStore(t, 40, "lru")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				key := string(rune('a' + (worker+j)%10))
				_, _ = s.Put(key, strings.NewReader(strings.Repeat(key, 10)), Meta{})
				if f, err := s.Open(key); err == nil {
					_, _ = io.Copy(io.Discard, f)
					_ = f.Close()
				}
			}
		}(i)
	}
	wg.Wait()

	st := s.Stats()
	if st.UsedBytes > 40 {
		t.Fatalf("已用空间 %d 超出容量 40", st.UsedBytes)
	}
	if st.Items == 0 {
		t.Fatal("并发写入后缓存不应为空")
	}
}

func TestOverwriteSameKeyKeepsData(t *testing.T) {
	s := newTestStore(t, 1024, "lru")
	mustPut(t, s, "k", "first", 0)
	// 同一个 key 覆盖写：新数据已落到同一路径，旧的索引清理不能把文件删掉。
	mustPut(t, s, "k", "second-longer", 0)

	if got := mustRead(t, s, "k"); got != "second-longer" {
		t.Fatalf("覆盖后内容 = %q", got)
	}
	st := s.Stats()
	if st.Items != 1 {
		t.Fatalf("items = %d, 期望 1", st.Items)
	}
	if st.UsedBytes != int64(len("second-longer")) {
		t.Fatalf("usedBytes = %d, 期望 %d", st.UsedBytes, len("second-longer"))
	}
}

func TestConcurrentSameKeyWrites(t *testing.T) {
	s := newTestStore(t, 1<<20, "lru")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = s.Put("same", strings.NewReader(strings.Repeat("z", 100)), Meta{})
		}(i)
	}
	wg.Wait()
	if got := mustRead(t, s, "same"); len(got) != 100 {
		t.Fatalf("并发覆盖写后内容长度 = %d, 期望 100", len(got))
	}
}

func TestUnknownPolicy(t *testing.T) {
	if _, err := NewPolicy("fifo"); err == nil {
		t.Fatal("未实现的策略应报错")
	}
}
