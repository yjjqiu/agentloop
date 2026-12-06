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

func writeHandoff(t *testing.T, root, slug, stage, content string) string {
	t.Helper()
	path := filepath.Join(root, "artifacts", slug, ".agentdeck", "handoff", stage+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, path, content)
	return path
}

const handoffFixture = `# 交接说明
## inputs_used
- 需求报告
## outputs
- 技术方案
## decisions
- 采用方案 A
## assumptions
- 无
## open_questions
- 无
## next_focus
- 进入开发
`

// TestGateFreshnessForDispatchedStage 校验本 run 派发过的阶段必须写本轮的新产物 / 新交接包。
func TestGateFreshnessForDispatchedStage(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	art := filepath.Join(root, "artifacts", run.slug, "01-requirement", "requirement-report.md")
	if err := os.MkdirAll(filepath.Dir(art), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 需求\n")
	state := artifactTestState("TASK-01", "artifacts/"+run.slug+"/01-requirement/requirement-report.md")
	run.setSession("TASK-01", "s1") // 记录本轮派发时间
	writeHandoff(t, root, run.slug, "TASK-01", handoffFixture)

	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(art, old, old); err != nil {
		t.Fatal(err)
	}
	if err := m.checkGate(run, state, "TASK-01"); err == nil || !strings.Contains(err.Error(), "产物是本轮派发之前") {
		t.Fatalf("旧产物应被新鲜度检查拦下，实际: %v", err)
	}

	// 产物换成新的，但交接包还是旧的：同样应失败。
	if err := os.WriteFile(art, []byte("# 新需求\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	handoff := filepath.Join(root, "artifacts", run.slug, ".agentdeck", "handoff", "TASK-01.md")
	if err := os.Chtimes(handoff, old, old); err != nil {
		t.Fatal(err)
	}
	if err := m.checkGate(run, state, "TASK-01"); err == nil || !strings.Contains(err.Error(), "交接包是本轮派发之前") {
		t.Fatalf("旧交接包应被新鲜度检查拦下，实际: %v", err)
	}
}

// TestGateSkipsFreshnessForUndispatchedStage 校验恢复旧任务时，本 run 没派发过的已完成阶段不被新鲜度误伤。
func TestGateSkipsFreshnessForUndispatchedStage(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	art := filepath.Join(root, "artifacts", run.slug, "01-requirement", "requirement-report.md")
	if err := os.MkdirAll(filepath.Dir(art), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 旧需求\n")
	handoff := writeHandoff(t, root, run.slug, "TASK-01", handoffFixture)
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(art, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(handoff, old, old); err != nil {
		t.Fatal(err)
	}

	state := artifactTestState("TASK-01", "01-requirement/requirement-report.md")
	if err := m.checkGate(run, state, "TASK-01"); err != nil {
		t.Fatalf("本 run 未派发过的阶段不应做新鲜度要求: %v", err)
	}
}

// TestHandoffSectionsRequireContent 校验六节必须按标题解析且有非空内容，仅出现节名不算通过。
func TestHandoffSectionsRequireContent(t *testing.T) {
	root := t.TempDir()
	_, run := newPipelineTestManager(root)

	writeHandoff(t, root, run.slug, "TASK-01", handoffFixture)
	if err := checkHandoff(run, "TASK-01"); err != nil {
		t.Fatalf("完整的六节交接包应通过: %v", err)
	}

	// 只有节名、空内容：不再因为子串出现就算齐全。
	empty := `## inputs_used
## outputs
## decisions
## assumptions
## open_questions
## next_focus
`
	writeHandoff(t, root, run.slug, "TASK-01", empty)
	if err := checkHandoff(run, "TASK-01"); err == nil || !strings.Contains(err.Error(), "内容为空") {
		t.Fatalf("空节交接包应失败，实际: %v", err)
	}

	// 兼容列表 / 加粗行内写法。
	inline := `- **inputs_used**: 需求报告
- **outputs**: 技术方案
- **decisions**: 采用方案 A
- **assumptions**: 无
- **open_questions**: 无
- **next_focus**: 进入开发
`
	writeHandoff(t, root, run.slug, "TASK-01", inline)
	if err := checkHandoff(run, "TASK-01"); err != nil {
		t.Fatalf("列表 / 加粗写法应被宽松解析: %v", err)
	}
}
