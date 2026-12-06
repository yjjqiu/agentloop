package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ptyHost 是跨平台的伪终端句柄：Windows 用 ConPTY，Linux/macOS 用 POSIX PTY。
type ptyHost interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	Resize(cols, rows int) error
	Wait(ctx context.Context) (uint32, error)
	Close() error
	PID() int // 终端根进程，用来统计这个会话的内存占用
}

// Event 是推给前端的一条终端事件。
type Event struct {
	Type     string `json:"type"`
	Data     string `json:"data,omitempty"`
	ExitCode int    `json:"exitCode,omitempty"`
	Reset    bool   `json:"reset,omitempty"` // 这条 data 是新会话的完整历史，前端要先清屏
	Gen      int64  `json:"gen,omitempty"`   // 会话代次（启动毫秒时间戳），用来识别 id 被复用
}

// Session 是一个 PTY 会话。
type Session struct {
	ID       string
	Label    string
	title    string
	agent    string // 会话对应的 CLI id（流水线派发时写入，界面用来画品牌头像）
	Cwd      string
	Started  time.Time // 启动时刻，用来在 CLI 的会话记录里定位本终端对应的文件
	pid      int       // 终端根进程，资源明细用
	pty      ptyHost
	mu       sync.Mutex
	subs     map[chan Event]struct{}
	buffer   []byte
	totalOut int64 // 从会话启动到现在的累计输出字节数，断线重连时用来只补差量
	lastOut  time.Time
	state    string
	exitCode int
	exitedAt time.Time // 进程退出时刻，用于 TTL / 数量驱逐
	closed   bool      // PTY 句柄是否已关闭（防止重复关闭）
}

// maxBuffer 控制重连时能回放多少历史输出。
const maxBuffer = 256 * 1024

const (
	// maxSessions 是会话总数上限，防止无界创建终端耗尽 FD / 内存。
	maxSessions = 32
	// maxRetainedExited 是最多保留多少个已退出会话供查看（超出后驱逐最旧的）。
	maxRetainedExited = 16
	// exitedSessionTTL 是已退出会话的保留时长，超时即驱逐。
	exitedSessionTTL = time.Hour
)

// sessionEvictInterval 是后台驱逐已退出会话的周期；变量形式便于测试缩短。
var sessionEvictInterval = 5 * time.Minute

// sessionStartPTY 是 Start 启动 PTY 的测试注入点。
var sessionStartPTY = startPTY

// appendBuffer 记录输出，方便晚订阅的前端补齐历史。
// 超过上限时从尾部保留，并尽量把起点挪到完整的 ANSI 序列上，避免重放时把半截转义当文字。
func (s *Session) appendBuffer(chunk []byte) {
	s.mu.Lock()
	s.buffer = append(s.buffer, chunk...)
	s.totalOut += int64(len(chunk))
	if len(s.buffer) > maxBuffer {
		cut := len(s.buffer) - maxBuffer
		window := s.buffer[cut:]
		if len(window) > 4096 {
			window = window[:4096]
		}
		if idx := bytes.IndexByte(window, 0x1b); idx >= 0 {
			cut += idx
		}
		s.buffer = s.buffer[cut:]
	}
	s.lastOut = time.Now()
	s.mu.Unlock()
}

// OutputSig 返回当前输出总字节数和最后一次输出的时间，
// 供流水线判断 CLI 是否已经静止（TUI 启动完成）。
func (s *Session) OutputSig() (int, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.buffer), s.lastOut
}

// ansiPattern 匹配 ANSI 颜色、光标和 OSC 标题序列。
var ansiPattern = regexp.MustCompile("\x1b(?:\\[[0-9;?=>]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|[@-_])")

// boxOnly 判断一行是不是只有边框字符（终端 UI 的分隔线）。
var boxOnly = regexp.MustCompile(`^[\s─━═╌╍┄┅┈┉│┃┆┇┊┋╭╮╯╰┌┐└┘]+$`)

// TailText 返回最近的终端输出（已去掉控制序列），给看板卡片做实时预览。
func (s *Session) TailText(max int) string {
	s.mu.Lock()
	raw := make([]byte, 0, min(len(s.buffer), max*8))
	if len(s.buffer) > max*8 {
		raw = append(raw, s.buffer[len(s.buffer)-max*8:]...)
	} else {
		raw = append(raw, s.buffer...)
	}
	s.mu.Unlock()

	text := ansiPattern.ReplaceAllString(strings.ToValidUTF8(string(raw), ""), "")
	text = strings.ReplaceAll(text, "\r", "")
	lines := make([]string, 0, 8)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || boxOnly.MatchString(line) {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) > 4 {
		lines = lines[len(lines)-4:]
	}
	out := strings.Join(lines, " · ")
	if len([]rune(out)) > max {
		out = string([]rune(out)[:max])
	}
	return out
}

// PlainText 返回去掉 ANSI 控制序列的完整终端文本，阶段结束后归档用。
func (s *Session) PlainText(max int) string {
	s.mu.Lock()
	raw := make([]byte, 0, len(s.buffer))
	if max > 0 && len(s.buffer) > max {
		raw = append(raw, s.buffer[len(s.buffer)-max:]...)
	} else {
		raw = append(raw, s.buffer...)
	}
	s.mu.Unlock()

	text := ansiPattern.ReplaceAllString(strings.ToValidUTF8(string(raw), ""), "")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

// SessionSnapshot 是给前端列表用的只读视图。
type SessionSnapshot struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Title     string `json:"title,omitempty"` // 流水线会话的「任务 · 阶段」标记
	Agent     string `json:"agent,omitempty"` // 会话使用的 CLI id，界面用来画品牌头像
	Cwd       string `json:"cwd"`
	State     string `json:"state"`
	ExitCode  int    `json:"exitCode"`
	StartedAt int64  `json:"startedAt,omitempty"` // 启动毫秒时间戳；id 被复用时前端靠它重新要全量历史
}

// Snapshot 返回给前端列表用的只读视图。
func (s *Session) Snapshot() SessionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SessionSnapshot{
		ID: s.ID, Label: s.Label, Title: s.title, Agent: s.agent, Cwd: s.Cwd,
		State: s.state, ExitCode: s.exitCode, StartedAt: s.Started.UnixMilli(),
	}
}

// SetAgent 记录会话使用的 CLI id，供界面显示品牌头像。
func (s *Session) SetAgent(agent string) {
	s.mu.Lock()
	s.agent = agent
	s.mu.Unlock()
}

// AgentID 返回会话使用的 CLI id（可能为空）。
func (s *Session) AgentID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent
}

// SetTitle 给会话加一个可读标记（流水线用来标「任务 · 阶段」）。
func (s *Session) SetTitle(title string) {
	s.mu.Lock()
	s.title = title
	s.mu.Unlock()
}

func (s *Session) setState(state string, code int) {
	s.mu.Lock()
	s.state = state
	s.exitCode = code
	s.mu.Unlock()
}

// State 返回 running / exited / error。
func (s *Session) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// broadcast 在持有 s.mu 时完成非阻塞发送；unsubscribe 也在同一把锁内删除并关闭。
// 这样广播不会拿到一个即将被关闭的 channel，避免 send on closed channel 把 daemon 打崩。
func (s *Session) broadcast(event Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- event:
		default: // 订阅者太慢就丢帧，别把终端堵死
		}
	}
}

// subscribeWithHistory 原子地注册订阅并取回历史，避免重复或漏帧。
// since 是前端已经收到的字节数，只补之后的差量；since 太旧或会话代次不匹配时整段重放。
func (s *Session) subscribeWithHistory(since, gen int64) ([]byte, bool, chan Event) {
	ch := make(chan Event, 256)
	s.mu.Lock()
	defer s.mu.Unlock()
	start := s.totalOut - int64(len(s.buffer))
	// daemon 重启后会话 id 可能被复用；代次对不上就把旧进度作废。
	if gen != 0 && gen != s.Started.UnixMilli() {
		since = 0
	}
	var history []byte
	reset := false
	switch {
	case since <= 0 || since > s.totalOut || since < start:
		history = append([]byte(nil), s.buffer...)
		reset = true
	case since < s.totalOut:
		history = append([]byte(nil), s.buffer[since-start:]...)
	}
	s.subs[ch] = struct{}{}
	return history, reset, ch
}

func (s *Session) unsubscribe(ch chan Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 幂等：重复退订不能二次 close。
	if _, ok := s.subs[ch]; ok {
		delete(s.subs, ch)
		close(ch)
	}
}

// closePTY 幂等地关闭 PTY 主句柄。进程退出后调用可立即释放 FD；
// 保留 buffer 中的有限文本尾巴，前端仍可通过 tail / 重连查看最近输出。
func (s *Session) closePTY() {
	s.mu.Lock()
	if s.closed || s.pty == nil {
		s.mu.Unlock()
		return
	}
	s.closed = true
	handle := s.pty
	s.mu.Unlock()
	_ = handle.Close()
}

// finish 是进程等待路径的收尾：记录退出状态、关闭 PTY、广播 exit，
// 然后关闭所有订阅 channel，保证已连接但没收到 exit（慢消费者丢帧）的 SSE 也能退出。
func (s *Session) finish(waitErr error, code uint32) {
	state := "exited"
	if waitErr != nil {
		state = "error"
	}
	s.mu.Lock()
	s.state = state
	s.exitCode = int(code)
	s.exitedAt = time.Now()
	s.mu.Unlock()
	s.closePTY()
	s.broadcast(Event{Type: "exit", ExitCode: int(code)})
	s.closeSubscribers()
}

// closeSubscribers 在持锁状态下移除并关闭全部订阅 channel。
// 与 broadcast / unsubscribe 使用同一把锁，关闭后不会再有 send-on-closed-channel。
func (s *Session) closeSubscribers() {
	s.mu.Lock()
	for ch := range s.subs {
		delete(s.subs, ch)
		close(ch)
	}
	s.mu.Unlock()
}

// SessionManager 管理所有 PTY 会话。
type SessionManager struct {
	mu        sync.Mutex
	seq       int
	items     map[string]*Session
	evictStop chan struct{}
	evictOnce sync.Once
}

// NewSessionManager 创建会话管理器，并启动后台驱逐循环：
// 不能只在新建会话时清理，否则一个空闲 daemon 会一直保留已退出会话。
func NewSessionManager() *SessionManager {
	m := &SessionManager{
		items:     make(map[string]*Session),
		evictStop: make(chan struct{}),
	}
	go m.evictLoop()
	return m
}

func (m *SessionManager) evictLoop() {
	ticker := time.NewTicker(sessionEvictInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.evictExited()
		case <-m.evictStop:
			return
		}
	}
}

// shutdownEviction 停止后台驱逐（主要给测试收尾）。
func (m *SessionManager) shutdownEviction() {
	m.evictOnce.Do(func() { close(m.evictStop) })
}

// Count 返回当前会话数。
func (m *SessionManager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.items)
}

// evictExited 驱逐过期 / 超量的已退出会话，释放 map 条目和残余句柄。
func (m *SessionManager) evictExited() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.evictExitedLocked(time.Now())
}

// evictExitedLocked 调用方必须持有 m.mu。
func (m *SessionManager) evictExitedLocked(now time.Time) {
	type exitedItem struct {
		id string
		at time.Time
	}
	exited := make([]exitedItem, 0, len(m.items))
	for id, s := range m.items {
		s.mu.Lock()
		state, at := s.state, s.exitedAt
		s.mu.Unlock()
		if state == "running" {
			continue
		}
		if !at.IsZero() && now.Sub(at) > exitedSessionTTL {
			m.removeLocked(id)
			continue
		}
		exited = append(exited, exitedItem{id: id, at: at})
	}
	if len(exited) <= maxRetainedExited {
		return
	}
	sort.Slice(exited, func(i, j int) bool { return exited[i].at.Before(exited[j].at) })
	for i := 0; i < len(exited)-maxRetainedExited; i++ {
		m.removeLocked(exited[i].id)
	}
}

// removeLocked 删除会话条目并关闭残余 PTY / 订阅；调用方必须持有 m.mu。
func (m *SessionManager) removeLocked(id string) {
	session := m.items[id]
	if session == nil {
		return
	}
	delete(m.items, id)
	session.closePTY()
	session.closeSubscribers()
}

// List 返回全部会话快照。
func (m *SessionManager) List() []SessionSnapshot {
	m.mu.Lock()
	items := make([]*Session, 0, len(m.items))
	for _, s := range m.items {
		items = append(items, s)
	}
	m.mu.Unlock()

	out := make([]SessionSnapshot, 0, len(items))
	for _, s := range items {
		out = append(out, s.Snapshot())
	}
	return out
}

// sessionUsage 是单个终端会话的资源占用，供顶栏「资源明细」面板展示。
type sessionUsage struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Label  string `json:"label"`
	Agent  string `json:"agent,omitempty"`
	Cwd    string `json:"cwd"`
	State  string `json:"state"`
	PID    int    `json:"pid"`
	Mem    uint64 `json:"mem"`
	Uptime int64  `json:"uptime"`
}

// Usage 返回全部会话的占用，按内存从大到小排序。
// 只有仍在运行的会话才去算内存：进程退出后 pid 可能被复用，算出来是别人的。
func (m *SessionManager) Usage() []sessionUsage {
	m.mu.Lock()
	items := make([]*Session, 0, len(m.items))
	for _, s := range m.items {
		items = append(items, s)
	}
	m.mu.Unlock()

	out := make([]sessionUsage, 0, len(items))
	runningPIDs := make([]int, 0, len(items))
	for _, s := range items {
		s.mu.Lock()
		usage := sessionUsage{
			ID:     s.ID,
			Title:  s.title,
			Label:  s.Label,
			Agent:  s.agent,
			Cwd:    s.Cwd,
			State:  s.state,
			PID:    s.pid,
			Uptime: int64(time.Since(s.Started).Seconds()),
		}
		s.mu.Unlock()
		if usage.State == "running" {
			runningPIDs = append(runningPIDs, usage.PID)
		}
		out = append(out, usage)
	}
	// 一次扫完进程表再算各会话的进程树。以前每个会话各扫一遍，4 个终端就是 4 次全表遍历。
	mem := processTreeMems(runningPIDs)
	for i := range out {
		if out[i].State == "running" {
			out[i].Mem = mem[out[i].PID]
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Mem != out[j].Mem {
			return out[i].Mem > out[j].Mem
		}
		return out[i].Uptime > out[j].Uptime
	})
	return out
}

// Start 在指定工作目录启动一个 PTY 会话。
func (m *SessionManager) Start(command, cwd string) (*Session, error) {
	if err := ptyAvailable(); err != nil {
		return nil, err
	}
	workdir := cwd
	if workdir == "" {
		workdir, _ = os.UserHomeDir()
	}
	if info, err := os.Stat(workdir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("工作目录不存在: %s", workdir)
	}
	// 与流水线派发一致的内存准入：API 直接创建终端也要受同一阈值约束。
	if err := memoryAdmissionError(); err != nil {
		return nil, err
	}

	// 创建新终端前先驱逐可以回收的旧会话，并检查总会话上限。
	m.mu.Lock()
	m.evictExitedLocked(time.Now())
	if len(m.items) >= maxSessions {
		m.mu.Unlock()
		return nil, fmt.Errorf("会话数已达上限（%d），请先关闭不需要的终端", maxSessions)
	}
	m.mu.Unlock()

	handle, err := sessionStartPTY(command, workdir, 120, 32)
	if err != nil {
		return nil, fmt.Errorf("启动失败: %w", err)
	}

	m.mu.Lock()
	// 并发 Start 可能同时通过上面的预检查，插入前再确认一次。
	m.evictExitedLocked(time.Now())
	if len(m.items) >= maxSessions {
		m.mu.Unlock()
		_ = handle.Close()
		// Close 只是结束进程；不 Wait 回收就会在 Unix 下留下僵尸进程。
		// 这里已经不在任何会话条目里，异步等待即可，不能阻塞 API。
		go func() { _, _ = handle.Wait(context.Background()) }()
		return nil, fmt.Errorf("会话数已达上限（%d），请先关闭不需要的终端", maxSessions)
	}
	m.seq++
	id := fmt.Sprintf("s%d", m.seq)
	session := &Session{
		ID:      id,
		Label:   command,
		Cwd:     workdir,
		Started: time.Now(),
		pid:     handle.PID(),
		pty:     handle,
		subs:    make(map[chan Event]struct{}),
		state:   "running",
	}
	m.items[id] = session
	m.mu.Unlock()

	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, readErr := handle.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				session.appendBuffer(chunk)
				session.broadcast(Event{
					Type: "data",
					Data: base64.StdEncoding.EncodeToString(chunk),
				})
			}
			if readErr != nil {
				break
			}
		}
		// 读端结束说明 PTY 不会再产出；关掉主句柄释放 FD（保留 buffer 尾巴供查看）。
		session.closePTY()
	}()

	go func() {
		code, waitErr := handle.Wait(context.Background())
		session.finish(waitErr, code)
	}()

	return session, nil
}

func (m *SessionManager) get(id string) *Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.items[id]
}

// SetTitle 给会话设置可读标记。
func (m *SessionManager) SetTitle(id, title string) {
	if s := m.get(id); s != nil {
		s.SetTitle(title)
	}
}

// SetAgent 给会话设置 CLI id（流水线派发时用）。
func (m *SessionManager) SetAgent(id, agent string) {
	if s := m.get(id); s != nil {
		s.SetAgent(agent)
	}
}

// Write 往会话里写输入。
func (m *SessionManager) Write(id string, data []byte) error {
	session := m.get(id)
	if session == nil {
		return fmt.Errorf("会话不存在")
	}
	_, err := session.pty.Write(data)
	return err
}

// Resize 调整 PTY 尺寸。
func (m *SessionManager) Resize(id string, cols, rows int) {
	session := m.get(id)
	if session == nil || cols < 2 || rows < 2 {
		return
	}
	_ = session.pty.Resize(cols, rows)
}

// Close 结束会话并释放 PTY / SSE 订阅。
func (m *SessionManager) Close(id string) {
	session := m.get(id)
	if session == nil {
		return
	}
	session.closePTY()
	session.closeSubscribers()
	m.mu.Lock()
	delete(m.items, id)
	m.mu.Unlock()
}

// Stream 把会话输出以 SSE 推给前端。
func (m *SessionManager) Stream(w http.ResponseWriter, r *http.Request, id string) {
	session := m.get(id)
	if session == nil {
		writeError(w, http.StatusNotFound, "会话不存在")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "不支持流式输出")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	query := r.URL.Query()
	since, _ := strconv.ParseInt(query.Get("since"), 10, 64)
	gen, _ := strconv.ParseInt(query.Get("gen"), 10, 64)
	history, reset, ch := session.subscribeWithHistory(since, gen)
	defer session.unsubscribe(ch)

	// 先补历史，晚订阅也不丢输出；reset 表示前端要先清屏再写。
	if len(history) > 0 || reset {
		writeSSE(w, Event{
			Type:  "data",
			Data:  base64.StdEncoding.EncodeToString(history),
			Reset: reset,
			Gen:   session.Started.UnixMilli(),
		})
		flusher.Flush()
	}
	if snapshot := session.Snapshot(); snapshot.State != "running" {
		writeSSE(w, Event{Type: "exit", ExitCode: snapshot.ExitCode})
		flusher.Flush()
		return
	}

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case event, open := <-ch:
			if !open {
				return
			}
			writeSSE(w, event)
			flusher.Flush()
			if event.Type == "exit" {
				return
			}
		}
	}
}
