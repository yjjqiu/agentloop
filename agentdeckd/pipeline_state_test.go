package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPatchStateConcurrentWrites 校验临时的状态写文件是唯一的：
// 旧实现共用 workflow-state.json.agentdeck.tmp，并发写会出现 rename ENOENT / 搬走对方字节。
func TestPatchStateConcurrentWrites(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "workflow-state.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	const writers = 20
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := patchState(path, func(doc map[string]any) {
				doc[fmt.Sprintf("k%d", i)] = i
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发 patchState 不应失败: %v", err)
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("并发写后状态文件必须仍是合法 JSON: %v", err)
	}
	// 串行化后所有写入者的键都必须保留；只校验“合法 JSON”会放过 lost update。
	for i := 0; i < writers; i++ {
		key := fmt.Sprintf("k%d", i)
		if got, ok := doc[key]; !ok || got != float64(i) {
			t.Fatalf("并发写丢键 %s：got=%v ok=%v，文件内容=%v", key, got, ok, doc)
		}
	}
	if len(doc) != writers {
		t.Fatalf("应保留 %d 个键，实际 %d: %v", writers, len(doc), doc)
	}

	// 不允许残留固定 tmp 或本次写入的临时文件。
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("发现残留临时文件: %s", entry.Name())
		}
	}
}

// TestSlugFromRequirementUnique 校验同一分钟内生成的任务 slug 不再互相覆盖。
func TestSlugFromRequirementUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		slug := slugFromRequirement("同一个需求")
		if seen[slug] {
			t.Fatalf("slug 重复: %s", slug)
		}
		seen[slug] = true
		if !validSlug(slug) {
			t.Fatalf("生成的 slug 应合法: %q", slug)
		}
	}
}

// TestValidSlug 校验显式 slug 的路径逃逸防护。
func TestValidSlug(t *testing.T) {
	valid := []string{"TASK-03", "demo-0102-1504-ab12cd", "slug_1"}
	invalid := []string{"", ".", "..", "../x", "a/b", `a\b`, "/abs/path", "..\\x"}
	for _, slug := range valid {
		if !validSlug(slug) {
			t.Errorf("应接受 slug %q", slug)
		}
	}
	for _, slug := range invalid {
		if validSlug(slug) {
			t.Errorf("应拒绝 slug %q", slug)
		}
	}
}

// TestCreateRunWorkspaceSlugCollision 校验随机后缀碰撞时不会覆盖已有工作区，
// 而是重试；连续碰撞则明确报错。旧实现可能复用固定临时/目录名并互相覆盖。
func TestCreateRunWorkspaceSlugCollision(t *testing.T) {
	root := t.TempDir()
	oldNow, oldSuffix := slugNow, slugSuffix
	t.Cleanup(func() { slugNow, slugSuffix = oldNow, oldSuffix })

	fixed := time.Date(2026, 12, 6, 10, 0, 0, 0, time.Local)
	slugNow = func() time.Time { return fixed }
	slugSuffix = func() string { return "deadbeef" }

	slug, err := createRunWorkspace(root, "碰撞测试")
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, "artifacts", slug, "workflow-state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := createRunWorkspace(root, "碰撞测试"); err == nil ||
		!strings.Contains(err.Error(), "无法创建唯一的工作区目录") {
		t.Fatalf("连续后缀碰撞应明确报错，实际: %v", err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("碰撞不得删除已有工作区: %v", err)
	}
	if string(before) != string(after) {
		t.Fatal("碰撞不得覆盖已有工作区的状态文件")
	}

	// 第一次碰撞后换一个后缀，应能正常创建第二个工作区。
	calls := 0
	slugSuffix = func() string {
		calls++
		if calls == 1 {
			return "deadbeef"
		}
		return "cafebabe"
	}
	slug2, err := createRunWorkspace(root, "碰撞测试")
	if err != nil {
		t.Fatalf("后缀变化后应重试成功: %v", err)
	}
	if slug2 == slug {
		t.Fatal("碰撞重试后应得到不同的工作区")
	}
	if _, err := os.Stat(filepath.Join(root, "artifacts", slug2)); err != nil {
		t.Fatalf("重试创建的工作区应存在: %v", err)
	}
}
