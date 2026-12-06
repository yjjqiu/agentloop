package main

// 流水线生命周期：启动 / 暂停 / 继续 / 人工打回，以及驱动租约。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 同一个任务同一时刻只允许一个 daemon 实例驱动。租约写在 artifacts 里，
// 这样另一个端口 / 另一个外壳打开同一份任务时能发现冲突，而不是两边同时派发。
const (
	leaseTTL   = 90 * time.Second
	leaseRenew = 25 * time.Second
	// leaseLockTimeout 是跨实例租约临界区的等待上限；抢不到锁直接报冲突，
	// 而不是无限重试把 API 挂死。
	leaseLockTimeout = 10 * time.Second
	leaseLockRetry   = 5 * time.Millisecond
	// leaseFailureLimit 是连续续租失败多少次后暂停 run，避免租约过期后 run 还活着。
	leaseFailureLimit = 3
)

// errLeaseInvalid 表示租约文件存在但不是完整的合法 JSON（可能正在写入）。
var errLeaseInvalid = errors.New("lease file invalid")

// leaseWriteFile 是租约写文件的测试注入点。
var leaseWriteFile = atomicWriteFile

func leasePath(root, slug string) string {
	return filepath.Join(root, "artifacts", slug, ".agentdeck", "lease.json")
}

func leaseLockPath(root, slug string) string {
	return leasePath(root, slug) + ".lock"
}

// loadLease 读取租约并把「不存在」「内容损坏」「IO 错误」区分开。
func loadLease(path string) (leaseDoc, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return leaseDoc{}, false, nil
		}
		return leaseDoc{}, false, err
	}
	var doc leaseDoc
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Owner == "" {
		return leaseDoc{}, true, errLeaseInvalid
	}
	return doc, true, nil
}

// leaseExpired 判断租约是否已过期（时间解析失败也按过期处理）。
func leaseExpired(doc leaseDoc, now time.Time) bool {
	exp, err := time.Parse(time.RFC3339, doc.ExpiresAt)
	return err != nil || now.After(exp)
}

// activeLease 返回仍然有效的租约；过期 / 损坏的租约视为无人持有。
func activeLease(root, slug string) leaseDoc {
	doc, ok, err := loadLease(leasePath(root, slug))
	if err != nil || !ok || leaseExpired(doc, time.Now()) {
		return leaseDoc{}
	}
	return doc
}

// leaseLockStripes 用固定数量的互斥锁按路径哈希分片，给同进程内的锁竞争者
// 串行化（跨实例仍靠文件协议），同时避免为每个历史 run 永久保留一个 mutex。
var leaseLockStripes [64]sync.Mutex

func leaseLockFor(path string) *sync.Mutex {
	var h uint32 = 2166136261
	for i := 0; i < len(path); i++ {
		h ^= uint32(path[i])
		h *= 16777619
	}
	return &leaseLockStripes[h%uint32(len(leaseLockStripes))]
}

// 测试注入点：分别在 rename 隔离之前 / 之后（身份判定之前）模拟「锁被替换」，
// 生产环境保持 nil，不引入额外开销。
var (
	leaseReclaimBeforeRenameHook func()
	leaseReclaimAfterRenameHook  func()
	leaseReleaseBeforeRenameHook func()
	leaseReleaseAfterRenameHook  func()
)

// quarantineLockName 返回与锁同目录的唯一隔离名，保证 rename 在同一文件系统内原子完成。
func quarantineLockName(lock, kind string) string {
	return fmt.Sprintf("%s.%s-%s", lock, kind, randomHex(8))
}

// restoreQuarantinedLock 把误搬进隔离名的锁原样放回锁路径。
// 用 os.Link 而不是 os.Rename：目标路径若已有新锁则 link 失败，绝不覆盖。
// 恢复失败时保留隔离副本并记录日志，绝不静默丢弃唯一副本。
func restoreQuarantinedLock(quarantine, lock string) {
	if err := os.Link(quarantine, lock); err != nil {
		log.Printf("警告：无法把隔离的锁恢复回 %s（保留副本 %s）：%v", lock, quarantine, err)
		return
	}
	if err := os.Remove(quarantine); err != nil {
		log.Printf("警告：锁已恢复回 %s，但清理隔离副本 %s 失败：%v", lock, quarantine, err)
	}
}

// reclaimStaleLock 原子地隔离并回收 stale 锁。
// 先把锁路径整体 rename 到唯一隔离名，再用 inode + 内容确认被移动的正是刚才看到的
// stale 锁：确认后才删除隔离副本；若移动过来的其实是别人新建的有效锁，则原样恢复。
// 这样既没有 Stat→Remove 窗口，也不会按锁路径误删新锁。
func reclaimStaleLock(lock string) bool {
	f, err := os.Open(lock)
	if err != nil {
		return false
	}
	raw, readErr := io.ReadAll(f)
	before, statErr := f.Stat()
	_ = f.Close()
	if readErr != nil || statErr != nil || time.Since(before.ModTime()) <= leaseLockTimeout {
		return false
	}

	if hook := leaseReclaimBeforeRenameHook; hook != nil {
		hook()
	}
	quarantine := quarantineLockName(lock, "stale")
	if err := os.Rename(lock, quarantine); err != nil {
		return false
	}
	if hook := leaseReclaimAfterRenameHook; hook != nil {
		hook()
	}
	moved, statErr := os.Stat(quarantine)
	movedRaw, rawErr := os.ReadFile(quarantine)
	if statErr != nil || rawErr != nil || !os.SameFile(before, moved) || string(movedRaw) != string(raw) {
		// 身份不符：隔离副本是他人的有效锁，放回原路径；恢复失败会保留副本并记录。
		restoreQuarantinedLock(quarantine, lock)
		return false
	}
	if err := os.Remove(quarantine); err != nil {
		// 锁路径已经空出，其他实例可以重新建立锁；保留隔离副本并记录，不按锁路径删除。
		log.Printf("警告：stale 锁已隔离但删除副本 %s 失败：%v", quarantine, err)
		return false
	}
	return true
}

// releaseLeaseLock 原子地隔离并删除本实例写入的锁文件。
// 先读取 token / inode，再把锁路径 rename 到唯一隔离名，最后按被移动对象复核
// inode 与 token：确认是自己的锁才删除隔离副本；若期间路径被换成新锁，则原样恢复。
func releaseLeaseLock(lock, token string) {
	f, err := os.Open(lock)
	if err != nil {
		return
	}
	raw, readErr := io.ReadAll(f)
	info, statErr := f.Stat()
	_ = f.Close()
	if readErr != nil || statErr != nil || strings.TrimSpace(string(raw)) != token {
		return
	}

	if hook := leaseReleaseBeforeRenameHook; hook != nil {
		hook()
	}
	quarantine := quarantineLockName(lock, "release")
	if err := os.Rename(lock, quarantine); err != nil {
		return
	}
	if hook := leaseReleaseAfterRenameHook; hook != nil {
		hook()
	}
	moved, statErr := os.Stat(quarantine)
	movedRaw, rawErr := os.ReadFile(quarantine)
	if statErr != nil || rawErr != nil || !os.SameFile(info, moved) ||
		strings.TrimSpace(string(movedRaw)) != token {
		// 期间锁路径被替换成他人的新锁：原样恢复，绝不删除。
		restoreQuarantinedLock(quarantine, lock)
		return
	}
	if err := os.Remove(quarantine); err != nil {
		log.Printf("警告：本实例的租约锁已隔离但删除副本 %s 失败：%v", quarantine, err)
	}
}

// withLeaseLock 用 O_EXCL 锁文件把跨实例的租约读改写串行化。
// 崩溃残留的锁超过 leaseLockTimeout 后会被视为 stale 自动回收。
func withLeaseLock(root, slug string, fn func() error) error {
	lock := leaseLockPath(root, slug)
	mu := leaseLockFor(lock)
	mu.Lock()
	defer mu.Unlock()
	deadline := time.Now().Add(leaseLockTimeout)
	token := randomHex(16)
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			if _, writeErr := f.WriteString(token); writeErr != nil {
				_ = f.Close()
				_ = os.Remove(lock)
				return writeErr
			}
			_ = f.Close()
			defer releaseLeaseLock(lock, token)
			return fn()
		}
		if !os.IsExist(err) {
			return err
		}
		if info, statErr := os.Stat(lock); statErr == nil && time.Since(info.ModTime()) > leaseLockTimeout {
			reclaimStaleLock(lock)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("租约锁繁忙（%s）", lock)
		}
		time.Sleep(leaseLockRetry)
	}
}

func (m *PipelineManager) leaseDocFor(run *pipelineRun, now time.Time) leaseDoc {
	host, _ := os.Hostname()
	return leaseDoc{
		Owner:     m.instanceID,
		RunID:     run.runID,
		Host:      host,
		PID:       os.Getpid(),
		Slug:      run.slug,
		UpdatedAt: now.Format(time.RFC3339),
		ExpiresAt: now.Add(leaseTTL).Format(time.RFC3339),
	}
}

// acquireLease 原子地获取租约：在跨实例锁内做 read-check-write。
// force 或同一实例的旧 run 可以覆盖；其他活跃持有者返回冲突。
func (m *PipelineManager) acquireLease(run *pipelineRun, force bool) error {
	p := leasePath(run.root, run.slug)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return withLeaseLock(run.root, run.slug, func() error {
		now := time.Now()
		doc, exists, err := loadLease(p)
		if err != nil && !errors.Is(err, errLeaseInvalid) {
			return err
		}
		if exists {
			if errors.Is(err, errLeaseInvalid) {
				// 损坏内容不能直接当“空闲”：若文件年轻，可能另一实例正在写；
				// 只有超过 TTL 的残留才可回收。
				info, statErr := os.Stat(p)
				if statErr == nil && now.Sub(info.ModTime()) <= leaseTTL {
					return fmt.Errorf("租约文件损坏或正在写入（%s），请稍后重试", p)
				}
			} else if !leaseExpired(doc, now) {
				if doc.Owner != m.instanceID && !force {
					return fmt.Errorf("该任务正被另一个 AgentDeck 实例驱动（%s，租约到 %s）；确认接管后再强制启动",
						doc.Host, doc.ExpiresAt)
				}
			}
		}
		newDoc := m.leaseDocFor(run, now)
		raw, err := json.MarshalIndent(newDoc, "", "  ")
		if err != nil {
			return err
		}
		if err := leaseWriteFile(p, append(raw, '\n'), 0o644); err != nil {
			return err
		}
		run.mu.Lock()
		run.leaseAt = now
		run.mu.Unlock()
		return nil
	})
}

// renewLease 定期续租；过期、被接管或写失败都会计数，连续失败后暂停 run。
// 返回值表示本次 tick 之后 run 是否仍持有可派发的租约：false 时调用方不得执行 step。
func (m *PipelineManager) renewLease(run *pipelineRun, gen int64) bool {
	run.mu.Lock()
	recent := time.Since(run.leaseAt) < leaseRenew
	run.mu.Unlock()
	if recent {
		return true
	}
	// 与 Stop 的变更锁串行化：Stop 标记 stopped 之后不得再写租约文件，
	// 否则 Stop 释放的租约会被在途续租重新写回来。
	run.mutMu.Lock()
	defer run.mutMu.Unlock()
	if !run.stepValid(gen) {
		return false
	}
	now := time.Now()
	p := leasePath(run.root, run.slug)
	err := withLeaseLock(run.root, run.slug, func() error {
		doc, exists, loadErr := loadLease(p)
		if loadErr != nil {
			return loadErr
		}
		if !exists {
			return fmt.Errorf("租约文件已被移除")
		}
		if doc.Owner != m.instanceID || doc.RunID != run.runID {
			return fmt.Errorf("租约已被其他实例或新 run 接管")
		}
		newDoc := m.leaseDocFor(run, now)
		raw, marshalErr := json.MarshalIndent(newDoc, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		if writeErr := leaseWriteFile(p, append(raw, '\n'), 0o644); writeErr != nil {
			return writeErr
		}
		return nil
	})
	if err != nil {
		if fails := run.noteLeaseFailure(); fails >= leaseFailureLimit {
			// 用 setIfCurrent 防止 Stop 已经把状态写成 stopped 后又被 paused 覆盖。
			run.setIfCurrent(gen, "paused", fmt.Sprintf(
				"租约续租连续 %d 次失败，已暂停调度避免另一实例重复驱动：%v", fails, err))
		}
		return false
	}
	run.clearLeaseFailure()
	run.mu.Lock()
	run.leaseAt = now
	run.mu.Unlock()
	return true
}

// releaseLease 只删除「本实例 + 本 run」持有的租约；旧 run 或接管者不会被误删。
func (m *PipelineManager) releaseLease(run *pipelineRun) {
	p := leasePath(run.root, run.slug)
	if _, err := os.Stat(filepath.Dir(p)); err != nil {
		return
	}
	_ = withLeaseLock(run.root, run.slug, func() error {
		doc, exists, err := loadLease(p)
		if err != nil || !exists {
			return nil
		}
		if doc.Owner != m.instanceID || doc.RunID != run.runID {
			return nil
		}
		return os.Remove(p)
	})
}

// Start 启动（或重启）一个 slug 的调度。force 用于明确接管 LoopForge 宿主驱动的任务。
// 整个替换过程在 lifecycleMu 内完成：旧循环先停下并确认退出，新 run 先拿到租约和
// 唯一循环代次后才发布到 m.runs，因此并发 Start 最终只会留下一个活跃循环。
func (m *PipelineManager) Start(root, slug, requirement string, force bool) (PipelineRunView, error) {
	if root == "" {
		return PipelineRunView{}, errors.New("缺少 root")
	}
	if slug == "" {
		var err error
		slug, err = createRunWorkspace(root, requirement)
		if err != nil {
			return PipelineRunView{}, err
		}
	} else if !validSlug(slug) {
		return PipelineRunView{}, fmt.Errorf("slug 不合法：%q", slug)
	}
	statePath := filepath.Join(root, "artifacts", slug, "workflow-state.json")
	if _, err := os.Stat(statePath); err != nil {
		return PipelineRunView{}, fmt.Errorf("找不到 %s", statePath)
	}

	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()

	// 同一个任务同一时刻只能有一个驱动者。LoopForge 宿主（runtime_mode=ide）
	// 自己在跑的时候，AgentDeck 不默默插手。
	if state, _, err := readState(root, slug); err == nil && !force {
		if state.RuntimeMode != "" && state.RuntimeMode != "agentdeck" {
			return PipelineRunView{}, fmt.Errorf(
				"该任务由 LoopForge 宿主（runtime_mode=%s）驱动；确认由 AgentDeck 接管后再强制启动", state.RuntimeMode)
		}
	}

	key := pipeKey(root, slug)
	m.mu.Lock()
	old := m.runs[key]
	m.evictTerminalRunsLocked(time.Now())
	m.mu.Unlock()

	// 先把旧循环停稳再动终端；stopAndWait 返回后不会再有旧 step 在途派发。
	// 如果 5 秒仍未退出，后续 dispatch 的代数复检和启动后复检会兜住孤儿终端。
	if old != nil {
		old.stopAndWait(5 * time.Second)
		m.closeRun(old)
	}

	run := &pipelineRun{
		root:       filepath.Clean(root),
		slug:       slug,
		status:     "running",
		sessions:   map[string]string{},
		attempts:   map[string]int{},
		dispatched: map[string]time.Time{},
		confirmed:  map[string]bool{},
		reworks:    map[string]int{},
		editions:   detectEditions(root),
		startedAt:  time.Now(),
		runID:      randomHex(16),
		cancel:     make(chan struct{}),
	}

	if requirement != "" {
		_ = os.WriteFile(filepath.Join(root, "artifacts", slug, "requirement.txt"), []byte(requirement), 0o644)
	}
	if err := m.acquireLease(run, force); err != nil {
		return PipelineRunView{}, err
	}

	gen, cancel, done, ok := run.claimLoop()
	if !ok {
		m.releaseLease(run)
		return PipelineRunView{}, errors.New("无法占用调度循环")
	}

	m.mu.Lock()
	m.runs[key] = run
	m.evictTerminalRunsLocked(time.Now())
	m.mu.Unlock()
	go m.loop(run, gen, cancel, done)
	return run.view(), nil
}

// Stop 停止调度，不关闭已经开着的终端。
// 先取得 run 的变更锁：这会把任何在途 step 等完，然后才标记 stopped 并推进代次。
// 锁里完成后再 releaseLease，保证 Stop 返回后不会再有旧 step 写状态文件 / 收尾终端。
func (m *PipelineManager) Stop(root, slug string) {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	run, ok := m.runs[pipeKey(root, slug)]
	m.mu.Unlock()
	if !ok {
		return
	}
	run.mutMu.Lock()
	run.set("stopped", "已停止")
	run.stop()
	run.mutMu.Unlock()
	// 被变更锁挡在门外的 step 之后会因代次 / 终态复检而静默退出。
	m.releaseLease(run)
}

// closeRun 回收一个被替换的 run 还开着的阶段终端。
func (m *PipelineManager) closeRun(run *pipelineRun) {
	for _, stage := range run.sessionStages() {
		m.finishStage(run, stage, "restarted")
	}
}

// stop 幂等地结束调度循环，并推进代次让在途 step 立即失效。
// close 在锁内完成，避免与 claimLoop 替换 cancel / cancelOnce 交叉。
// cancel 可能尚未由 claimLoop 初始化，这里做 nil 防御，不能在 close(nil) 上 panic。
func (r *pipelineRun) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gen++
	r.cancelOnce.Do(func() {
		if r.cancel != nil {
			close(r.cancel)
		}
	})
}

// stopAndWait 结束循环并等待它确认退出；超时后仍返回，避免 API 被一个卡住的循环拖死。
func (r *pipelineRun) stopAndWait(timeout time.Duration) {
	r.mu.Lock()
	done := r.loopDone
	running := r.loopRunning
	r.mu.Unlock()
	r.stop()
	if !running || done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// waitLoopRetire 等待当前循环退出，最多 timeout；返回是否已经退出。
func (r *pipelineRun) waitLoopRetire(timeout time.Duration) bool {
	r.mu.Lock()
	done := r.loopDone
	running := r.loopRunning
	r.mu.Unlock()
	if !running {
		return true
	}
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// loopRetireTimeout 是 ensureLoop 等旧循环退出的单次上限；测试里可缩短。
var loopRetireTimeout = 3 * time.Second

// ensureLoop 确保这个 run 有一个调度循环。并发调用只会有一个 claim 成功。
// 旧循环超时未退出、或 claim 始终失败时必须返回错误；调用方据此拒绝 Resume / Reject
// 并释放本次重新获取的租约，绝不能把没有循环的 run 标成 running 后返回成功。
func (m *PipelineManager) ensureLoop(run *pipelineRun) error {
	for attempt := 0; attempt < 3; attempt++ {
		if gen, cancel, done, ok := run.claimLoop(); ok {
			run.set("running", "")
			go m.loop(run, gen, cancel, done)
			return nil
		}
		// 已有一个活循环：正常情况直接复用它。
		if run.loopIsRunning() && !isTerminalStatus(run.state()) {
			return nil
		}
		// 终态下看到的“活循环”通常正在退出，等它 retire 后再抢一次。
		if !run.waitLoopRetire(loopRetireTimeout) {
			return fmt.Errorf("旧调度循环在 %v 内仍未退出", loopRetireTimeout)
		}
	}
	return errors.New("无法占用调度循环")
}

// beginResume 在 m.mu 下取得 run 并标记“恢复中”。标记与查询在同一临界区完成：
// Snapshot 的终态驱逐看到 resuming 会跳过它，避免 run 刚取得指针就被移出 map，
// 随后却启动了一个无人管理的循环。
func (m *PipelineManager) beginResume(key string) *pipelineRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[key]
	if run == nil {
		return nil
	}
	run.mu.Lock()
	run.resuming = true
	run.mu.Unlock()
	return run
}

// endResume 清除恢复标记，让 run 重新参与终态驱逐。
func (m *PipelineManager) endResume(run *pipelineRun) {
	run.mu.Lock()
	run.resuming = false
	run.mu.Unlock()
}

// Resume 从暂停 / 停止 / 终态继续驱动当前阶段。
// Stop 会释放租约，因此恢复前必须重新获取：拿不到就拒绝恢复，绝不能在没有租约的
// 状态下重新派发终端，否则会与另一个实例重复驱动同一任务。
func (m *PipelineManager) Resume(root, slug string) error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	run := m.beginResume(pipeKey(root, slug))
	if run == nil {
		return nil
	}
	defer m.endResume(run)
	if err := m.acquireLease(run, false); err != nil {
		return fmt.Errorf("恢复失败：无法重新获取租约：%w", err)
	}
	run.confirm(run.currentStage())
	if err := m.ensureLoop(run); err != nil {
		// 循环未确认启动：保持原状态，并释放本次刚获取的租约。
		m.releaseLease(run)
		return fmt.Errorf("恢复失败：%w", err)
	}
	run.set("running", "")
	return nil
}

// confirm 记住用户已经确认过某个门禁阶段，下一次检查直接放行。
func (r *pipelineRun) confirm(stage string) {
	if stage == "" {
		return
	}
	r.mu.Lock()
	r.confirmed[stage] = true
	r.mu.Unlock()
}

func (r *pipelineRun) isConfirmed(stage string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.confirmed[stage]
}

// clearConfirm 消费掉一次人工确认。重跑后如果门禁再次失败，需要重新暂停等人确认，
// 不能因为一次点击就自动无限重跑。
func (r *pipelineRun) clearConfirm(stage string) {
	r.mu.Lock()
	delete(r.confirmed, stage)
	r.mu.Unlock()
}

func (r *pipelineRun) currentStage() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stage
}

// Reject 是人工打回：把当前阶段退回指定上游阶段，并把原因交给下一轮返工。
func (m *PipelineManager) Reject(root, slug, stage, target, reason string) (PipelineRunView, error) {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	run := m.beginResume(pipeKey(root, slug))
	if run == nil {
		return PipelineRunView{}, errors.New("这个任务没有正在调度的流水线")
	}
	defer m.endResume(run)
	if !validSlug(slug) {
		return PipelineRunView{}, fmt.Errorf("slug 不合法：%q", slug)
	}
	state, path, err := readState(root, slug)
	if err != nil {
		return PipelineRunView{}, fmt.Errorf("读取 workflow-state.json 失败: %w", err)
	}
	if stage == "" {
		stage = state.CurrentStage
		if stage == "" || stage == "FINAL" {
			stage = run.currentStage()
		}
	}
	if stageIndex(stage) < 0 {
		return PipelineRunView{}, fmt.Errorf("未知阶段：%s", stage)
	}
	if target == "" {
		target = reworkTarget(stage)
	}
	if target == "" {
		target = previousStage(stage)
	}
	if stageIndex(target) < 0 || stageIndex(target) >= stageIndex(stage) {
		return PipelineRunView{}, errors.New("只能打回到当前阶段之前的上游阶段")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "人工打回：按当前报告重新处理"
	}

	// 打回会让终态 run 重新拉起调度循环；和 Resume 一样，重启前必须重新持有租约。
	if err := m.acquireLease(run, false); err != nil {
		return PipelineRunView{}, fmt.Errorf("打回失败：无法重新获取租约：%w", err)
	}

	round := run.bumpRework(target)
	m.finishStage(run, stage, "rejected")
	run.resetAttempt(target)
	if err := writeRejectReason(root, slug, target, stage, reason, round); err != nil {
		// 已经持有租约但打回失败：必须把本次获取的租约释放，不能让 run 空占租约。
		m.releaseLease(run)
		return PipelineRunView{}, err
	}
	if err := patchState(path, func(mp map[string]any) {
		mp["current_stage"] = target
		mp["last_event"] = stage + "_rejected"
		mp["next_target"] = stageMeta[target].Executor
		setStageStatus(mp, target, "pending")
		// 被打回的一方也回到 pending，返工完成后不会带着旧结论立刻再判一次。
		setStageStatus(mp, stage, "pending")
		mp["updated_at"] = time.Now().Format(time.RFC3339)
	}); err != nil {
		m.releaseLease(run)
		return PipelineRunView{}, err
	}
	run.setStage(target)
	// 终态 run 的循环已经退出；Reject 改了状态后需要重新拉起一个（已有活循环时幂等复用）。
	// 循环没有确认启动时不得标 running / 返回成功，并释放刚拿到的租约。
	if err := m.ensureLoop(run); err != nil {
		m.releaseLease(run)
		return PipelineRunView{}, fmt.Errorf("打回失败：%w", err)
	}
	run.set("running", fmt.Sprintf("人工打回 %s → %s（第 %d 轮）",
		stageMeta[stage].Label, stageMeta[target].Label, round))
	return run.view(), nil
}
