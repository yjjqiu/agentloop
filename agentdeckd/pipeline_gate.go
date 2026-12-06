package main

// 阶段门禁：产物、交接包和产物新鲜度校验。

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// gateFreshnessSlack 容忍文件系统时间戳精度 / 写盘先后，与返工新鲜度逻辑一致。
const gateFreshnessSlack = 2 * time.Second

func handoffPath(run *pipelineRun, stage string) string {
	return filepath.Join(run.root, "artifacts", run.slug, ".agentdeck", "handoff", stage+".md")
}

// checkGate 校验阶段真的产出了黑板上的文件，并且留下了可用的交接包。
func (m *PipelineManager) checkGate(run *pipelineRun, state wfState, stage string) error {
	if err := m.checkArtifact(run, state, stage); err != nil {
		return err
	}
	if err := checkHandoff(run, stage); err != nil {
		return err
	}
	// 本 run 本轮派发过的阶段，产物和交接包都必须写于派发之后；
	// 没派发过的阶段（恢复旧任务时早已完成）不做新鲜度要求，避免误伤恢复流程。
	if at, ok := run.dispatchedAt(stage); ok {
		floor := at.Add(-gateFreshnessSlack)
		newest := newestArtifact(run, state, stage)
		if !newest.IsZero() && newest.Before(floor) {
			return fmt.Errorf("产物是本轮派发之前写的（%s），确认后重跑本阶段", newest.Format("15:04:05"))
		}
		if mtime := fileMtime(handoffPath(run, stage)); !mtime.IsZero() && mtime.Before(floor) {
			return fmt.Errorf("交接包是本轮派发之前写的（%s），确认后重跑本阶段", mtime.Format("15:04:05"))
		}
	}
	return nil
}

// checkFinalCompletionGate 是 workflow_completed / FINAL 的完成门禁：
// 最终阶段必须和正常推进一样通过产物 + 交接包检查；显式复用旧 workspace 时，
// 产物 / 交接包还必须写在本 run 开始之后，避免旧报告直接放行。
func (m *PipelineManager) checkFinalCompletionGate(run *pipelineRun, state wfState) error {
	last := finalStage()
	if last == "" {
		return nil
	}
	if err := m.checkGate(run, state, last); err != nil {
		return err
	}
	start := run.startTime()
	if start.IsZero() {
		return nil
	}
	floor := start.Add(-gateFreshnessSlack)
	if newest := newestArtifact(run, state, last); newest.IsZero() || newest.Before(floor) {
		return fmt.Errorf("最终阶段 %s 的产物早于本 run 开始时间，确认后重跑最终阶段", last)
	}
	if mtime := fileMtime(handoffPath(run, last)); mtime.IsZero() || mtime.Before(floor) {
		return fmt.Errorf("最终阶段 %s 的交接包早于本 run 开始时间，确认后重跑最终阶段", last)
	}
	return nil
}

// checkArtifact 校验阶段上报的产物文件真实存在且非空。
func (m *PipelineManager) checkArtifact(run *pipelineRun, state wfState, stage string) error {
	dir := filepath.Join(run.root, "artifacts", run.slug)
	check := func(p string) error {
		abs := resolveArtifactPath(run, p)
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() || info.Size() == 0 {
			return fmt.Errorf("产物不存在或为空：%s", p)
		}
		return nil
	}
	if p := stageArtifactPath(state, stage); p != "" {
		return check(p)
	}
	if raw, ok := state.Stages[stage]; ok {
		var info struct {
			Artifacts []string `json:"artifacts"`
		}
		if json.Unmarshal(raw, &info) == nil {
			for _, p := range info.Artifacts {
				if err := check(p); err != nil {
					return err
				}
			}
			if len(info.Artifacts) > 0 {
				return nil
			}
		}
	}
	expected := filepath.Join(dir, stageMeta[stage].Dir)
	found := false
	_ = filepath.WalkDir(expected, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(p), ".md") {
			if info, e := d.Info(); e == nil && info.Size() > 0 {
				found = true
			}
		}
		return nil
	})
	if !found {
		return fmt.Errorf("%s 里没有非空 Markdown 产物", stageMeta[stage].Dir)
	}
	return nil
}

// handoffSections 是交接包必须包含的六节，下一阶段靠它接住上下文。
var handoffSections = []string{
	"inputs_used", "outputs", "decisions", "assumptions", "open_questions", "next_focus",
}

// handoffHeader 判断一行是不是某个必填节的标题，并返回标题后的行内内容。
// 兼容现有交接包的 Markdown 标题、加粗列表项、`name:` 等写法，宁可宽松。
func handoffHeader(line string) (section, inline string, ok bool) {
	trimmed := strings.TrimSpace(line)
	// 去掉列表 / 引用 / 标题标记；`- **inputs_used**: ...` 会变成 `inputs_used**: ...`。
	trimmed = strings.TrimSpace(strings.TrimLeft(trimmed, "#>+-*` \t"))
	trimmed = strings.TrimSpace(stripLeadingNumber(trimmed))
	lower := strings.ToLower(trimmed)
	for _, name := range handoffSections {
		if !strings.HasPrefix(lower, name) {
			continue
		}
		rest := strings.TrimSpace(trimmed[len(name):])
		rest = strings.TrimSpace(strings.TrimLeft(rest, "*_`"))
		if rest == "" {
			return name, "", true
		}
		if strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "：") {
			inline := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(rest, ":"), "："))
			return name, inline, true
		}
	}
	return "", "", false
}

// stripLeadingNumber 去掉 `1.` / `2)` 这类标题编号。
func stripLeadingNumber(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && (s[i] == '.' || s[i] == ')') {
		i++
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		return s[i:]
	}
	return s
}

// parseHandoff 按节标题切分交接包：每个必填节必须有非空内容，空标题不算完成。
func parseHandoff(raw string) map[string]string {
	content := make(map[string]*strings.Builder)
	current := ""
	for _, line := range strings.Split(raw, "\n") {
		if section, inline, ok := handoffHeader(line); ok {
			current = section
			if content[current] == nil {
				content[current] = &strings.Builder{}
			}
			if inline != "" {
				content[current].WriteString(inline)
				content[current].WriteByte('\n')
			}
			continue
		}
		if current != "" {
			content[current].WriteString(line)
			content[current].WriteByte('\n')
		}
	}
	out := make(map[string]string, len(content))
	for section, b := range content {
		if text := strings.TrimSpace(b.String()); text != "" {
			out[section] = text
		}
	}
	return out
}

// checkHandoff 校验交接包存在且六节都有实际内容；独立终端方案里，交接包就是阶段之间的接口。
func checkHandoff(run *pipelineRun, stage string) error {
	path := handoffPath(run, stage)
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("交接包缺失（.agentdeck/handoff/%s.md）", stage)
	}
	sections := parseHandoff(string(raw))
	missing := make([]string, 0, len(handoffSections))
	for _, section := range handoffSections {
		if sections[section] == "" {
			missing = append(missing, section)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("交接包缺少 %s 节或内容为空", strings.Join(missing, " / "))
	}
	return nil
}
