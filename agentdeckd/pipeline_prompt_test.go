package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpstreamInputsResolveArtifactPaths 复现 prompt 层的双层 artifacts 前缀：
// 根目录相对和 artifacts 目录相对的两种写法都必须解析到同一个真实文件。
func TestUpstreamInputsResolveArtifactPaths(t *testing.T) {
	root := t.TempDir()
	_, run := newPipelineTestManager(root)
	art := filepath.Join(root, "artifacts", run.slug, "01-requirement", "requirement-report.md")
	if err := os.MkdirAll(filepath.Dir(art), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 需求报告\n")

	cases := []string{
		"artifacts/" + run.slug + "/01-requirement/requirement-report.md",
		"01-requirement/requirement-report.md",
	}
	for _, artifactPath := range cases {
		state := artifactTestState("TASK-01", artifactPath)
		inputs := upstreamInputs(run, state, "TASK-02")
		if len(inputs) != 1 {
			t.Fatalf("artifact_path=%q 应只列出 1 个上游输入，实际 %v", artifactPath, inputs)
		}
		if inputs[0] != art {
			t.Fatalf("artifact_path=%q 解析成 %q，期望 %q", artifactPath, inputs[0], art)
		}
		if strings.Contains(inputs[0], filepath.Join("artifacts", run.slug, "artifacts", run.slug)) {
			t.Fatalf("不应出现双层 artifacts 前缀: %q", inputs[0])
		}
	}
}

// TestPromptArtifactPathRejectsEscape 校验回退分支同样做 containment：
// 解析器拒绝的 ../ 路径不能再被拼回项目外读取。
func TestPromptArtifactPathRejectsEscape(t *testing.T) {
	root := t.TempDir()
	_, run := newPipelineTestManager(root)
	outside := filepath.Join(filepath.Dir(root), "outside-secret.md")
	writeArtifact(t, outside, "TOPSECRET-CONTENT\n")
	t.Cleanup(func() { _ = os.Remove(outside) })

	base := filepath.Join(root, "artifacts", run.slug)
	rel, err := filepath.Rel(base, outside)
	if err != nil {
		t.Fatal(err)
	}
	if got := promptArtifactPath(run, rel); got != "" {
		t.Fatalf("越界路径应返回空，实际 %q", got)
	}
	if got := promptArtifactPath(run, filepath.ToSlash(rel)); got != "" {
		t.Fatalf("越界路径（正斜杠）应返回空，实际 %q", got)
	}

	raw, _ := json.Marshal(map[string]any{"status": "completed", "artifact_path": rel})
	state := wfState{Stages: map[string]json.RawMessage{"TASK-01": raw}}
	for _, input := range upstreamInputs(run, state, "TASK-02") {
		if strings.Contains(input, "outside-secret") {
			t.Fatalf("上游输入不应包含越界路径: %v", input)
		}
	}

	failedRaw, _ := json.Marshal(map[string]any{"status": "failed", "artifact_path": rel})
	failed := wfState{Stages: map[string]json.RawMessage{"CODE-REVIEW": failedRaw}}
	if packet := rejectPacket(run, failed, "TASK-03"); strings.Contains(packet, "TOPSECRET-CONTENT") {
		t.Fatalf("返工包不得读取项目外文件: %s", packet)
	}
}

// TestRejectPacketResolveArtifactPaths 校验返工包也走同一套产物路径解析。
func TestRejectPacketResolveArtifactPaths(t *testing.T) {
	root := t.TempDir()
	_, run := newPipelineTestManager(root)
	report := filepath.Join(root, "artifacts", run.slug, "03-code", "review-report.md")
	if err := os.MkdirAll(filepath.Dir(report), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, report, "REVIEW: 立即修复空指针\n")

	cases := []string{
		"artifacts/" + run.slug + "/03-code/review-report.md",
		"03-code/review-report.md",
	}
	for _, artifactPath := range cases {
		raw, _ := json.Marshal(map[string]any{"status": "failed", "artifact_path": artifactPath})
		state := wfState{Stages: map[string]json.RawMessage{"CODE-REVIEW": raw}}
		packet := rejectPacket(run, state, "TASK-03")
		if !strings.Contains(packet, "立即修复空指针") {
			t.Fatalf("artifact_path=%q 的返工包应读到报告内容，实际: %s", artifactPath, packet)
		}
	}
}
