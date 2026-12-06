package main

// workflow-state.json 读写、阶段状态与产物路径工具。

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type wfState struct {
	CurrentStage string                     `json:"current_stage"`
	LastEvent    string                     `json:"last_event"`
	RuntimeMode  string                     `json:"runtime_mode"`
	Stages       map[string]json.RawMessage `json:"stages"`
	stageStatus  map[string]string
}

func (s wfState) status(key string) string {
	raw, ok := s.Stages[key]
	if !ok {
		return ""
	}
	var stage struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &stage); err != nil {
		return ""
	}
	return strings.ToLower(stage.Status)
}

func readState(root, slug string) (wfState, string, error) {
	path := filepath.Join(root, "artifacts", slug, "workflow-state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return wfState{}, path, err
	}
	var state wfState
	if err := json.Unmarshal(raw, &state); err != nil {
		return wfState{}, path, err
	}
	return state, path, nil
}

func fileMtime(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

func previousStage(stage string) string {
	for i, key := range stageOrder {
		if key == stage && i > 0 {
			return stageOrder[i-1]
		}
	}
	return ""
}

// setStageStatus 只改某个阶段的 status，保留其余字段。
func setStageStatus(doc map[string]any, stage, status string) {
	stages, _ := doc["stages"].(map[string]any)
	if stages == nil {
		stages = map[string]any{}
		doc["stages"] = stages
	}
	entry, _ := stages[stage].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
		stages[stage] = entry
	}
	entry["status"] = status
}

// resolveArtifactPath 把阶段上报的产物路径解析成实际文件路径。
// 相对路径先按项目根目录解析（如 artifacts/<slug>/01-requirement/xxx.md）；
// 该处不存在时兼容旧写法，再按 artifacts/<slug> 目录解析；绝对路径原样返回。
// 最终路径必须落在项目根目录之内，防止 ../ 之类的相对路径逃出项目。
func resolveArtifactPath(run *pipelineRun, p string) string {
	if p == "" {
		return ""
	}
	root := filepath.Clean(run.root)
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else if rootPath := filepath.Join(root, p); fileExists(rootPath) {
		abs = rootPath
	} else {
		abs = filepath.Join(root, "artifacts", run.slug, p)
	}
	if !withinDir(root, abs) {
		return ""
	}
	return abs
}

// fileExists 判断路径是否真实存在；解析产物路径时用来区分两种相对写法。
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// withinDir 判断 path 是否位于 dir 之内（含 dir 本身）；只做词法校验，不展开符号链接。
func withinDir(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// stageArtifactPath 取出阶段上报的产物路径。
func stageArtifactPath(state wfState, stage string) string {
	raw, ok := state.Stages[stage]
	if !ok {
		return ""
	}
	var info struct {
		ArtifactPath string   `json:"artifact_path"`
		Artifacts    []string `json:"artifacts"`
	}
	if json.Unmarshal(raw, &info) != nil {
		return ""
	}
	if info.ArtifactPath != "" {
		return info.ArtifactPath
	}
	if len(info.Artifacts) > 0 {
		return info.Artifacts[0]
	}
	return ""
}

func stageIndex(stage string) int {
	for i, key := range stageOrder {
		if key == stage {
			return i
		}
	}
	return -1
}

// newestArtifact 返回阶段产物里最新的修改时间。
func newestArtifact(run *pipelineRun, state wfState, stage string) time.Time {
	dir := filepath.Join(run.root, "artifacts", run.slug)
	var newest time.Time
	touch := func(p string) {
		p = resolveArtifactPath(run, p)
		if p == "" {
			return
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if p := stageArtifactPath(state, stage); p != "" {
		touch(p)
	}
	if raw, ok := state.Stages[stage]; ok {
		var info struct {
			Artifacts []string `json:"artifacts"`
		}
		if json.Unmarshal(raw, &info) == nil {
			for _, p := range info.Artifacts {
				touch(p)
			}
		}
	}
	if newest.IsZero() {
		expected := filepath.Join(dir, stageMeta[stage].Dir)
		_ = filepath.WalkDir(expected, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if info, e := d.Info(); e == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
			return nil
		})
	}
	return newest
}

// stageArchiveMeta 记录阶段终端的收尾信息，方便事后区分「正常完成」和「被回收」。
type stageArchiveMeta struct {
	Stage       string `json:"stage"`
	Reason      string `json:"reason,omitempty"`
	ArchivedAt  string `json:"archived_at"`
	LogPath     string `json:"log_path,omitempty"`
	HandoffPath string `json:"handoff_path,omitempty"`
}

// archiveStage 把阶段终端输出落到 artifacts；keepSessions 为 false 时关闭进程。
// force 为 true 时无视 keepSessions 强制关闭，供硬超时这类安全上限使用。
func (m *PipelineManager) archiveStage(run *pipelineRun, stage, reason string, force bool) {
	id := run.session(stage)
	if id == "" {
		return
	}
	session := m.app.sessions.get(id)
	if session != nil {
		dir := filepath.Join(run.root, "artifacts", run.slug, ".agentdeck", "stages")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			logPath := filepath.Join(dir, stage+".log")
			_ = os.WriteFile(logPath, []byte(session.PlainText(512*1024)), 0o644)
			meta := stageArchiveMeta{
				Stage:       stage,
				Reason:      reason,
				ArchivedAt:  time.Now().Format(time.RFC3339),
				LogPath:     logPath,
				HandoffPath: filepath.Join(run.root, "artifacts", run.slug, ".agentdeck", "handoff", stage+".md"),
			}
			if raw, err := json.MarshalIndent(meta, "", "  "); err == nil {
				_ = os.WriteFile(filepath.Join(dir, stage+".json"), append(raw, '\n'), 0o644)
			}
		}
	}
	if !force && m.configFor(run.root).KeepSessions {
		return
	}
	m.app.sessions.Close(id)
	run.clearSession(stage)
}

// finishStage 是阶段收尾的唯一入口：归档输出、关闭终端并归还槽位。
// 阶段完成、失败、门禁不过、等人工确认、空闲回收都要走这里；否则暂停的 run
// 会把 300–500MB 的 CLI 一直挂在内存里（4G 服务器最怕这个）。
func (m *PipelineManager) finishStage(run *pipelineRun, stage, reason string) {
	m.archiveStage(run, stage, reason, false)
	m.releaseSlot(run, stage)
}

// finishStageForce 是硬超时的收尾入口：即使 keepSessions 也强制关闭终端，
// 否则超时后进程继续跑，而派发记录已被清掉，恢复后既不会再超时也不会重派。
func (m *PipelineManager) finishStageForce(run *pipelineRun, stage, reason string) {
	m.archiveStage(run, stage, reason, true)
	m.releaseSlot(run, stage)
}

// reconcileSessions 回收已经自行退出的阶段终端：CLI 收工或崩溃后进程先没了，
// 但绑定和槽位还留着；这里补归档、解除绑定并归还槽位。
func (m *PipelineManager) reconcileSessions(run *pipelineRun) {
	for _, stage := range run.sessionStages() {
		id := run.session(stage)
		if id == "" || m.sessionRunning(id) {
			continue
		}
		m.finishStage(run, stage, "exited")
	}
}

// sessionIdle 返回终端最后一次输出的时长；拿不到时返回 0。
func (m *PipelineManager) sessionIdle(id string) time.Duration {
	if session := m.app.sessions.get(id); session != nil {
		if _, last := session.OutputSig(); !last.IsZero() {
			return time.Since(last)
		}
	}
	return 0
}

func nextStage(stage string) string {
	for i, key := range stageOrder {
		if key == stage && i+1 < len(stageOrder) {
			return stageOrder[i+1]
		}
	}
	return ""
}

func nextPending(state wfState) string {
	for _, key := range stageOrder {
		switch state.status(key) {
		case "completed", "passed":
			continue
		}
		return key
	}
	return ""
}

// patchState 读改写 workflow-state.json，保留未知字段。
func patchState(path string, mutate func(map[string]any)) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	mutate(doc)
	next, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".agentdeck.tmp"
	if err := os.WriteFile(tmp, append(next, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// createRunWorkspace 从需求创建 artifacts 目录和初始 workflow-state.json。
func createRunWorkspace(root, requirement string) (string, error) {
	root = filepath.Clean(root)
	slug := slugFromRequirement(requirement)
	dir := filepath.Join(root, "artifacts", slug)
	for _, sub := range []string{"01-requirement", "02-design", "03-code", "04-e2e", "05-knowledge", "01-solo"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return "", err
		}
	}
	now := time.Now()
	taskID := strings.TrimSpace(strings.SplitN(requirement, "\n", 2)[0])
	if taskID == "" {
		taskID = slug
	}
	if len([]rune(taskID)) > 40 {
		taskID = string([]rune(taskID)[:40])
	}

	stages := map[string]any{}
	for _, key := range stageOrder {
		stages[key] = map[string]any{"status": "pending", "executor": stageMeta[key].Executor}
	}
	stages["SOLO"] = map[string]any{"status": "pending", "executor": "solo-developer"}

	state := map[string]any{
		"version":        "1.3",
		"task_id":        taskID,
		"task_slug":      slug,
		"run_mode":       "auto",
		"runtime_mode":   "agentdeck",
		"size_class":     "medium",
		"current_stage":  "TASK-01",
		"last_event":     "workflow_initialized",
		"next_target":    "analyst",
		"workspace_root": root,
		"artifacts_dir":  dir,
		"created_at":     now.Format(time.RFC3339),
		"updated_at":     now.Format(time.RFC3339),
		"stages":         stages,
		"decisions":      []any{},
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "workflow-state.json"), append(raw, '\n'), 0o644); err != nil {
		return "", err
	}
	return slug, nil
}

func slugFromRequirement(requirement string) string {
	base := strings.TrimSpace(requirement)
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + 32)
		case strings.ContainsRune(" -_/", r):
			b.WriteByte('-')
		}
		if b.Len() >= 32 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "task"
	}
	return fmt.Sprintf("%s-%s", slug, time.Now().Format("0102-1504"))
}
