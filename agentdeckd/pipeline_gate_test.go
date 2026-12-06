package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// artifactTestState 构造一个只带 artifact_path 的阶段状态。
func artifactTestState(stage, artifactPath string) wfState {
	raw, _ := json.Marshal(map[string]any{"status": "completed", "artifact_path": artifactPath})
	return wfState{Stages: map[string]json.RawMessage{stage: raw}}
}

// TestCheckArtifactRootRelative 复现事故：agent 上报的是相对项目根目录的路径，
// 不能被拼成 artifacts/<slug>/artifacts/<slug>/... 的双层路径。
func TestCheckArtifactRootRelative(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	art := filepath.Join(root, "artifacts", run.slug, "01-requirement", "requirement-report.md")
	if err := os.MkdirAll(filepath.Dir(art), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 需求报告\n")

	rootRel := "artifacts/" + run.slug + "/01-requirement/requirement-report.md"
	state := artifactTestState("TASK-01", rootRel)
	if err := m.checkArtifact(run, state, "TASK-01"); err != nil {
		t.Fatalf("相对项目根目录的产物路径应通过门禁: %v", err)
	}

	// 旧写法（相对 artifacts/<slug> 目录）继续兼容。
	if err := os.Remove(art); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 需求报告\n")
	legacy := artifactTestState("TASK-01", "01-requirement/requirement-report.md")
	if err := m.checkArtifact(run, legacy, "TASK-01"); err != nil {
		t.Fatalf("相对 artifacts 目录的旧写法应通过门禁: %v", err)
	}

	// 文件缺失时必须失败，且报错仍展示 state 里的原始路径。
	if err := os.Remove(art); err != nil {
		t.Fatal(err)
	}
	err := m.checkArtifact(run, state, "TASK-01")
	if err == nil {
		t.Fatal("产物缺失时门禁应失败")
	}
	if !strings.Contains(err.Error(), rootRel) {
		t.Fatalf("报错应展示原始路径 %q，实际: %v", rootRel, err)
	}

	// 空文件同样视为产物不合格。
	writeArtifact(t, art, "")
	if err := m.checkArtifact(run, state, "TASK-01"); err == nil {
		t.Fatal("空产物应导致门禁失败")
	}
}

// TestNewestArtifactPathResolution 校验返工新鲜度检查同样能解析两种相对路径写法。
func TestNewestArtifactPathResolution(t *testing.T) {
	root := t.TempDir()
	_, run := newPipelineTestManager(root)
	art := filepath.Join(root, "artifacts", run.slug, "01-requirement", "requirement-report.md")
	if err := os.MkdirAll(filepath.Dir(art), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 需求报告\n")
	want := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(art, want, want); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{"根目录相对", "artifacts/" + run.slug + "/01-requirement/requirement-report.md"},
		{"artifacts 目录相对", "01-requirement/requirement-report.md"},
	} {
		state := artifactTestState("TASK-01", tc.path)
		got := newestArtifact(run, state, "TASK-01")
		if !got.Equal(want) {
			t.Fatalf("%s 解析后的产物修改时间 = %v，期望 %v", tc.name, got, want)
		}
	}

	// 文件不存在时不应误报新鲜度。
	if err := os.Remove(art); err != nil {
		t.Fatal(err)
	}
	state := artifactTestState("TASK-01", "artifacts/"+run.slug+"/01-requirement/requirement-report.md")
	if got := newestArtifact(run, state, "TASK-01"); !got.IsZero() {
		t.Fatalf("产物缺失时应返回零值，实际 %v", got)
	}
}

// TestCheckArtifactPathEscape 校验 ../ 不能把产物解析到项目根目录之外。
func TestCheckArtifactPathEscape(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	// 在项目根目录的上一级写一个真实文件，模拟逃逸目标。
	outside, err := os.CreateTemp(filepath.Dir(root), "outside-*.md")
	if err != nil {
		t.Fatal(err)
	}
	outsidePath := outside.Name()
	if err := outside.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outsidePath) })
	writeArtifact(t, outsidePath, "# 越界产物\n")

	rel, err := filepath.Rel(root, outsidePath)
	if err != nil {
		t.Fatal(err)
	}
	state := artifactTestState("TASK-01", rel)
	if err := m.checkArtifact(run, state, "TASK-01"); err == nil {
		t.Fatalf("项目根目录之外的产物应导致门禁失败：%s", rel)
	}
	if got := newestArtifact(run, state, "TASK-01"); !got.IsZero() {
		t.Fatalf("越界产物不应参与新鲜度判断，实际 %v", got)
	}
}

func writeArtifact(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
