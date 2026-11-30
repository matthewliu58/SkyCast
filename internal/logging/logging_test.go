package logging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waitEntries 轮询等待异步写入落库。
func waitEntries(t *testing.T, s *Store, trace string, want int) []Entry {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := s.Query(trace, 100)
		if err != nil {
			t.Fatalf("查询日志失败: %v", err)
		}
		if len(entries) >= want {
			return entries
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待入库超时：trace=%s 期望 %d 条", trace, want)
	return nil
}

func TestSetupFileAndDB(t *testing.T) {
	dir := t.TempDir()
	logger, store, closeFn, err := Setup(Config{
		Service: "edge", Node: "edge-test", Level: "debug",
		Dir: dir, File: "edge.log",
		DBPath: filepath.Join(dir, "edge.db"),
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer closeFn()
	if store == nil {
		t.Fatal("应启用日志库")
	}

	ctx := WithTrace(context.Background(), "trace-abc")
	logger.InfoContext(ctx, "第一条", "key", "v1")
	logger.WarnContext(ctx, "第二条", "n", 2)
	logger.Info("无链路日志")

	entries := waitEntries(t, store, "trace-abc", 2)
	seen := map[string]bool{}
	for _, e := range entries {
		if e.ID == "" || seen[e.ID] {
			t.Fatalf("日志条目 id 为空或重复: %+v", e)
		}
		seen[e.ID] = true
		if e.Trace != "trace-abc" || e.Service != "edge" || e.Node != "edge-test" {
			t.Fatalf("条目元信息不对: %+v", e)
		}
	}
	if entries[0].Msg != "第一条" || entries[0].Attrs["key"] != "v1" {
		t.Fatalf("首条内容不对: %+v", entries[0])
	}

	// 落盘文件应包含同样的 trace 与消息。
	b, err := os.ReadFile(filepath.Join(dir, "edge.log"))
	if err != nil {
		t.Fatalf("读日志文件: %v", err)
	}
	text := string(b)
	for _, want := range []string{"trace-abc", "第一条", "id=", "service=edge", "node=edge-test"} {
		if !strings.Contains(text, want) {
			t.Fatalf("落盘日志缺少 %q:\n%s", want, text)
		}
	}

	// 不带 trace 的日志也能入库（trace 为空）。
	all := waitEntries(t, store, "", 3)
	if len(all) != 3 {
		t.Fatalf("总条数 = %d, 期望 3", len(all))
	}
}

func TestRotation(t *testing.T) {
	dir := t.TempDir()
	logger, _, closeFn, err := Setup(Config{
		Service: "edge", Level: "info",
		Dir: dir, File: "r.log", MaxBytes: 512, Backups: 2,
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer closeFn()
	for i := 0; i < 40; i++ {
		logger.Info("轮转测试消息，用来把文件撑过上限", "i", i)
	}
	if _, err := os.Stat(filepath.Join(dir, "r.log.1")); err != nil {
		t.Fatalf("应产生轮转备份 r.log.1: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "r.log.3")); !os.IsNotExist(err) {
		t.Fatal("backups=2 时不应存在 r.log.3")
	}
}

func TestSanitizeTrace(t *testing.T) {
	cases := map[string]string{
		"abc-123_X":             "abc-123_X",
		"":                      "",
		"带中文":                   "",
		"a b":                   "",
		strings.Repeat("x", 65): "",
	}
	for in, want := range cases {
		if got := SanitizeTrace(in); got != want {
			t.Fatalf("SanitizeTrace(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestNewIDUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewID()
		if len(id) != 16 || seen[id] {
			t.Fatalf("ID 长度错误或重复: %q", id)
		}
		seen[id] = true
	}
}

func TestStoreRetention(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(filepath.Join(dir, "gc.db"), 3600)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer s.Close()
	// 手工插一条过期日志，再触发 gc。
	old := time.Now().Add(-2 * time.Hour).UnixNano()
	if _, err := s.db.Exec(`INSERT INTO logs(id, trace, ts, level, msg) VALUES('old','t',?,'INFO','过期')`, old); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.lastGC = time.Time{}
	s.mu.Unlock()
	s.gc()
	entries, err := s.Query("t", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("过期日志未被清理: %+v", entries)
	}
}
