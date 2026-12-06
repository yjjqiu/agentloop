package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func runMessage(r *pipelineRun) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.message
}

// TestEffectiveAgentArgsModeAndStageArgs 校验派发使用的是生效模式参数，而不是 agents.json 的静态默认。
func TestEffectiveAgentArgsModeAndStageArgs(t *testing.T) {
	def, ok := agentByID("claude-code")
	if !ok {
		t.Fatal("测试需要 claude-code 定义")
	}
	args := effectiveAgentArgs(def, CliOverride{Mode: "plan"}, []string{"--stage-only"})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--permission-mode plan") {
		t.Fatalf("只读模式参数没有进入生效参数: %v", args)
	}
	if strings.Contains(joined, "--dangerously-skip-permissions") {
		t.Fatalf("不应回落到危险的默认 bypass 参数: %v", args)
	}
	if !strings.HasSuffix(joined, "--stage-only") {
		t.Fatalf("阶段级参数应追加在最后: %v", args)
	}

	effective := def
	effective.Args = args
	command := buildAgentCommand(effective, "/usr/bin/claude", "执行任务")
	if !strings.Contains(command, "--permission-mode plan") || !strings.Contains(command, "--stage-only") {
		t.Fatalf("生效参数应到达最终命令: %s", command)
	}
	if strings.Contains(command, "--dangerously-skip-permissions") {
		t.Fatalf("最终命令不应含默认 bypass 参数: %s", command)
	}
}

// TestEffectiveAgentArgsExplicitOverrideWins 校验显式 Args 覆盖模式参数，但阶段参数仍会追加。
func TestEffectiveAgentArgsExplicitOverrideWins(t *testing.T) {
	def, _ := agentByID("codex")
	args := effectiveAgentArgs(def, CliOverride{Args: []string{"--custom-arg"}, Mode: "readonly"}, []string{"--stage"})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--custom-arg") || !strings.Contains(joined, "--stage") {
		t.Fatalf("显式覆盖参数和阶段参数都应生效: %v", args)
	}
	if strings.Contains(joined, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("显式覆盖时不应混入内置默认参数: %v", args)
	}
}

// TestInjectPromptReturnsErrorWhenSessionExited 校验注入失败不再静默返回。
func TestInjectPromptReturnsErrorWhenSessionExited(t *testing.T) {
	m, _ := newPipelineTestManager(t.TempDir())
	addPipelineTestSession(m, "s1", "", "exited")
	if err := m.injectPrompt("s1", "hello", true); err == nil {
		t.Fatal("终端已退出时 injectPrompt 应返回错误")
	}
}

// TestPromptFailedPausesAndReclaims 校验注入失败会暂停 run 并回收该终端。
func TestPromptFailedPausesAndReclaims(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	session := addPipelineTestSession(m, "s1", "starting", "running")
	run.sessions["TASK-01"] = "s1"
	m.acquireSlot(run, "TASK-01", 2)

	m.promptFailed(run, "TASK-01", "s1", errors.New("TUI 超时"), 0)

	if !session.pty.(*stubPty).closed {
		t.Fatal("注入失败后应回收终端")
	}
	if run.session("TASK-01") != "" {
		t.Fatal("阶段会话绑定应被清除")
	}
	if run.state() != "paused" || !strings.Contains(runMessage(run), "注入失败") {
		t.Fatalf("run 应进入 paused 并提示注入失败，实际 status=%q message=%q", run.state(), runMessage(run))
	}
	if m.liveCount() != 0 {
		t.Fatalf("槽位应归还，实际 %d", m.liveCount())
	}
}

// TestPromptFailedAfterStopLeavesSessionAndStatus 覆盖用户点名的回归：
// Stop 已推进代次后，旧代次的注入失败必须静默，不关闭应保留的 PTY、不覆盖 stopped。
func TestPromptFailedAfterStopLeavesSessionAndStatus(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	session := addPipelineTestSession(m, "s1", "starting", "running")
	run.sessions["TASK-01"] = "s1"
	m.acquireSlot(run, "TASK-01", 2)
	m.runs[pipeKey(root, run.slug)] = run

	gen, _, _, ok := run.claimLoop()
	if !ok {
		t.Fatal("claimLoop 应成功")
	}
	m.Stop(root, run.slug)

	m.promptFailed(run, "TASK-01", "s1", errors.New("TUI 超时"), gen)

	if session.pty.(*stubPty).closed {
		t.Fatal("Stop 之后旧代次的注入失败不得关闭 PTY")
	}
	if run.session("TASK-01") != "s1" {
		t.Fatal("Stop 之后不应解绑阶段终端")
	}
	if got := run.state(); got != "stopped" {
		t.Fatalf("旧代次的注入失败不得覆盖 stopped，实际 %q", got)
	}
	if msg := runMessage(run); msg != "已停止" {
		t.Fatalf("Stop 的提示不应被注入失败覆盖，实际 %q", msg)
	}
}

// TestWaitingDeadlinePausesWithDiagnostics 校验内存/槽位等待超时会暂停并带出诊断信息。
func TestWaitingDeadlinePausesWithDiagnostics(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	other := &pipelineRun{root: root, slug: "other"}
	m.live[slotKey(other, "TASK-03")] = struct{}{}
	run.setStage("TASK-01")
	run.mu.Lock()
	run.waitingSince = time.Now().Add(-waitingDeadline - time.Minute)
	run.mu.Unlock()

	if !m.checkWaitingDeadline(run) {
		t.Fatal("超过等待上限应触发暂停")
	}
	if run.state() != "paused" {
		t.Fatalf("应进入 paused，实际 %q", run.state())
	}
	msg := runMessage(run)
	for _, want := range []string{"TASK-01", "MB", "TASK-03", "等待终端资源"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("暂停提示应包含 %q: %s", want, msg)
		}
	}
	if _, waiting := run.waitingFor(); waiting {
		t.Fatal("超时转 paused 后应清掉 waitingSince")
	}
}
