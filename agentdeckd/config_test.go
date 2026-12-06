package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestChatPromptChoice 验证「要不要发提示词」的选择能落盘、能清除，且不丢其它偏好。
func TestChatPromptChoice(t *testing.T) {
	dir := t.TempDir()
	root := dir
	cfg := LoadConfig(dir)

	cfg.SetChatPref(root, ChatPref{Agent: "claude-code", Mode: "safe"})
	if pref := cfg.ChatPrefFor(root); pref.SendPrompt != nil {
		t.Fatalf("没选过时 SendPrompt 应为 nil: %#v", pref)
	}

	yes := true
	cfg.SetChatPref(root, ChatPref{Agent: "claude-code", Mode: "safe", SendPrompt: &yes})

	// 重新读盘，确认 null / true 能正确往返。
	reloaded := LoadConfig(dir)
	pref := reloaded.ChatPrefFor(root)
	if pref.SendPrompt == nil || !*pref.SendPrompt {
		t.Fatalf("选择没有持久化: %#v", pref)
	}
	if pref.Agent != "claude-code" || pref.Mode != "safe" {
		t.Fatalf("其它偏好被弄丢了: %#v", pref)
	}

	reloaded.ClearChatPromptChoice()
	cleared := LoadConfig(dir).ChatPrefFor(root)
	if cleared.SendPrompt != nil {
		t.Fatalf("清除后 SendPrompt 应为 nil: %#v", cleared)
	}
	if cleared.Agent != "claude-code" || cleared.Mode != "safe" {
		t.Fatalf("清除选择时不该动 CLI / 模式: %#v", cleared)
	}
}

// TestConfigBackupRecovery 校验主配置损坏时从 .bak 恢复，而不是静默重置为默认值。
func TestConfigBackupRecovery(t *testing.T) {
	dir := t.TempDir()
	cfg := LoadConfig(dir)
	if err := cfg.SetLastCwd("/first"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetLastCwd("/second"); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, "config.json.bak")
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("第二次保存应留下 .bak 备份: %v", err)
	}

	// 模拟断电 / 写一半：主文件变成截断 JSON。
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"lastCwd":`), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded := LoadConfig(dir)
	if reloaded.LastCwd != "/first" {
		t.Fatalf("应从备份恢复到 /first，实际 %q", reloaded.LastCwd)
	}
}

// TestConfigSaveFailureReturnsError 校验保存失败会返回给调用方，而不是假装成功。
func TestConfigSaveFailureReturnsError(t *testing.T) {
	cfg := LoadConfig(t.TempDir())
	// 指向不存在的目录，CreateTemp 必然失败。
	cfg.path = filepath.Join(t.TempDir(), "missing", "config.json")
	if err := cfg.SetLastCwd("/x"); err == nil {
		t.Fatal("写入失败时 SetLastCwd 应返回 error")
	}
}

// TestLimitJSONBody 校验 API JSON 路由的 1MB 上限。
func TestLimitJSONBody(t *testing.T) {
	var got error
	handler := limitJSONBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v any
		got = json.NewDecoder(r.Body).Decode(&v)
	}))
	body := `"` + strings.Repeat("a", maxJSONBody) + `"`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/test", strings.NewReader(body))
	handler.ServeHTTP(httptest.NewRecorder(), req)

	var maxErr *http.MaxBytesError
	if !errors.As(got, &maxErr) {
		t.Fatalf("超大 JSON 请求体应被 MaxBytesReader 拦下，实际错误: %v", got)
	}
}

func TestChatPromptChoiceFalse(t *testing.T) {
	dir := t.TempDir()
	cfg := LoadConfig(dir)
	no := false
	cfg.SetChatPref(dir, ChatPref{Agent: "codex", SendPrompt: &no})
	pref := cfg.ChatPrefFor(dir)
	if pref.SendPrompt == nil || *pref.SendPrompt {
		t.Fatalf("false 也应能保存: %#v", pref)
	}
}

// TestChatPrefResumeID 恢复点要能落盘，并且不丢其它偏好。
func TestChatPrefResumeID(t *testing.T) {
	dir := t.TempDir()
	id := "11111111-2222-3333-4444-555555555555"
	cfg := LoadConfig(dir)
	cfg.SetChatPref(dir, ChatPref{Agent: "claude-code", Mode: "safe", ResumeID: id})

	reloaded := LoadConfig(dir)
	pref := reloaded.ChatPrefFor(dir)
	if pref.ResumeID != id {
		t.Fatalf("恢复点没有持久化: %#v", pref)
	}
	if pref.Agent != "claude-code" || pref.Mode != "safe" {
		t.Fatalf("其它偏好被弄丢了: %#v", pref)
	}

	// 新建对话时清掉恢复点。
	reloaded.SetChatPref(dir, ChatPref{Agent: pref.Agent, Mode: pref.Mode})
	if got := LoadConfig(dir).ChatPrefFor(dir).ResumeID; got != "" {
		t.Fatalf("清掉后不应再有恢复点: %q", got)
	}
}
