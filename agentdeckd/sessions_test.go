package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestSession 造一个足够跑订阅逻辑的会话（不启动 PTY）。
func newTestSession() *Session {
	return &Session{
		Started: time.UnixMilli(1700000000000),
		subs:    map[chan Event]struct{}{},
	}
}

// TestSubscribeWithHistoryDelta 校验重连时只补差量，以及什么时候退回全量重放。
func TestSubscribeWithHistoryDelta(t *testing.T) {
	s := newTestSession()
	s.appendBuffer([]byte("hello"))

	// 已经收到全部输出：不再重放，也不需要清屏。
	history, reset, ch := s.subscribeWithHistory(5, s.Started.UnixMilli())
	if reset || len(history) != 0 {
		t.Fatalf("全量已收到时不该重放: reset=%v history=%q", reset, history)
	}
	s.unsubscribe(ch)

	// 收到 2 字节：只补 llo。
	history, reset, ch = s.subscribeWithHistory(2, s.Started.UnixMilli())
	if reset || string(history) != "llo" {
		t.Fatalf("差量重放错误: reset=%v history=%q", reset, history)
	}
	s.unsubscribe(ch)

	// 新客户端：全量 + 清屏。
	history, reset, ch = s.subscribeWithHistory(0, s.Started.UnixMilli())
	if !reset || string(history) != "hello" {
		t.Fatalf("新客户端应拿到全量: reset=%v history=%q", reset, history)
	}
	s.unsubscribe(ch)

	// 会话 id 被复用（代次不一致）：旧进度作废。
	history, reset, ch = s.subscribeWithHistory(5, s.Started.UnixMilli()+1)
	if !reset || string(history) != "hello" {
		t.Fatalf("代次不一致应全量重放: reset=%v history=%q", reset, history)
	}
	s.unsubscribe(ch)
}

// TestSubscribeWithHistoryTruncated 校验客户端进度比缓冲区还旧时只能全量重放。
func TestSubscribeWithHistoryTruncated(t *testing.T) {
	s := newTestSession()
	s.appendBuffer([]byte("0123456789"))
	// 模拟缓冲区被截断：只保留最后 4 字节，但 totalOut 仍是 10。
	s.buffer = s.buffer[6:]
	history, reset, ch := s.subscribeWithHistory(2, s.Started.UnixMilli())
	if !reset || string(history) != "6789" {
		t.Fatalf("进度早于缓冲区时应全量重放: reset=%v history=%q", reset, history)
	}
	s.unsubscribe(ch)
}

// TestBroadcastUnsubscribeConcurrent 复现 SSE 退订与 PTY 广播的竞态：
// 旧实现会向已关闭的 channel 发送而 panic；修复后发送与关闭在同一把锁内完成。
func TestBroadcastUnsubscribeConcurrent(t *testing.T) {
	s := newTestSession()
	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				s.broadcast(Event{Type: "data", Data: "x"})
			}
		}
	}()
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _, ch := s.subscribeWithHistory(0, s.Started.UnixMilli())
					s.unsubscribe(ch)
				}
			}
		}()
	}

	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestUnsubscribeIdempotent 校验重复退订不会二次 close channel。
func TestUnsubscribeIdempotent(t *testing.T) {
	s := newTestSession()
	_, _, ch := s.subscribeWithHistory(0, s.Started.UnixMilli())
	s.unsubscribe(ch)
	s.unsubscribe(ch) // 不应 panic
}

// TestSessionFinishClosesPTY 校验进程退出收尾会关闭 PTY 句柄，同时保留文本尾巴。
func TestSessionFinishClosesPTY(t *testing.T) {
	s := newTestSession()
	s.pty = &stubPty{}
	s.appendBuffer([]byte("tail text"))
	s.finish(nil, 0)

	if !s.pty.(*stubPty).closed {
		t.Fatal("进程退出后应关闭 PTY 句柄")
	}
	if got := s.State(); got != "exited" {
		t.Fatalf("退出状态应为 exited，实际 %q", got)
	}
	if tail := s.TailText(100); tail == "" {
		t.Fatal("关闭句柄后仍应保留文本尾巴供查看")
	}
}

// TestEvictExitedSessions 校验已退出会话的 TTL 与数量上限驱逐，运行中的会话不受影响。
func TestEvictExitedSessions(t *testing.T) {
	m := NewSessionManager()
	now := time.Now()
	running := &Session{ID: "live", subs: map[chan Event]struct{}{}, pty: &stubPty{}, state: "running"}
	m.items["live"] = running

	expired := &Session{ID: "expired", subs: map[chan Event]struct{}{}, pty: &stubPty{}, state: "exited",
		exitedAt: now.Add(-2 * exitedSessionTTL)}
	m.items["expired"] = expired
	m.evictExited()
	if _, ok := m.items["expired"]; ok {
		t.Fatal("超过 TTL 的已退出会话应被驱逐")
	}
	if _, ok := m.items["live"]; !ok {
		t.Fatal("运行中的会话不应被驱逐")
	}

	// 数量上限：保留最近 maxRetainedExited 个退出会话，最旧的先走。
	delete(m.items, "live")
	for i := 0; i < maxRetainedExited+5; i++ {
		id := fmt.Sprintf("e%d", i)
		m.items[id] = &Session{ID: id, subs: map[chan Event]struct{}{}, pty: &stubPty{}, state: "exited",
			exitedAt: now.Add(time.Duration(i) * time.Second)}
	}
	m.evictExited()
	if len(m.items) != maxRetainedExited {
		t.Fatalf("驱逐后应只剩 %d 个退出会话，实际 %d", maxRetainedExited, len(m.items))
	}
	if _, ok := m.items["e0"]; ok {
		t.Fatal("最旧的退出会话应先被驱逐")
	}
	if _, ok := m.items[fmt.Sprintf("e%d", maxRetainedExited+4)]; !ok {
		t.Fatal("最新的退出会话应保留")
	}
}

// TestSessionManagerCap 校验总会话数上限：达到上限后 Start 直接报错，不启动新进程。
func TestSessionManagerCap(t *testing.T) {
	m := NewSessionManager()
	for i := 0; i < maxSessions; i++ {
		id := fmt.Sprintf("s%d", i)
		m.items[id] = &Session{ID: id, subs: map[chan Event]struct{}{}, pty: &stubPty{}, state: "running"}
	}
	if _, err := m.Start("true", t.TempDir()); err == nil {
		t.Fatal("会话数达到上限后 Start 应返回错误")
	}
}

// TestAppendBufferTrimsAtEscape 校验超长缓冲裁剪时不会从半截 ANSI 序列开始。
func TestAppendBufferTrimsAtEscape(t *testing.T) {
	s := newTestSession()
	chunk := bytes.Repeat([]byte("a"), maxBuffer+100)
	// 保留窗口从第 100 字节开始，在第 120 字节放一个 ESC，裁剪后应从它开始。
	chunk[120] = 0x1b
	s.appendBuffer(chunk)

	if s.totalOut != int64(len(chunk)) {
		t.Fatalf("累计输出不对: got=%d want=%d", s.totalOut, len(chunk))
	}
	if len(s.buffer) > maxBuffer {
		t.Fatalf("缓冲区超过上限: %d", len(s.buffer))
	}
	if len(s.buffer) == 0 || s.buffer[0] != 0x1b {
		t.Fatalf("裁剪后应从 ESC 开始，实际首字节 %#x", s.buffer[0])
	}
}

// TestSessionFinishClosesSubscribers 直接断言进程退出时 SSE 订阅 channel 被关闭，
// 慢消费者即使没收到 exit 事件也能退出阻塞读取。
func TestSessionFinishClosesSubscribers(t *testing.T) {
	s := newTestSession()
	ch := make(chan Event, 1)
	s.subs[ch] = struct{}{}

	s.finish(nil, 0)

	deadline := time.After(time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
			// exit 事件会先进入缓冲，继续等到 channel 关闭。
			continue
		case <-deadline:
			t.Fatal("进程退出后 SSE 订阅 channel 应被关闭")
		}
	}
}

// reapSpyPTY 记录 Close / Wait 调用，用于验证并发上限兜底路径会回收进程。
type reapSpyPTY struct {
	mu       sync.Mutex
	closed   bool
	waited   bool
	waitDone chan struct{}
}

func (p *reapSpyPTY) Read([]byte) (int, error)    { return 0, io.EOF }
func (p *reapSpyPTY) Write(b []byte) (int, error) { return len(b), nil }
func (p *reapSpyPTY) Resize(int, int) error       { return nil }
func (p *reapSpyPTY) PID() int                    { return 0 }
func (p *reapSpyPTY) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}
func (p *reapSpyPTY) Wait(context.Context) (uint32, error) {
	p.mu.Lock()
	p.waited = true
	p.mu.Unlock()
	if p.waitDone != nil {
		select {
		case <-p.waitDone:
		default:
			close(p.waitDone)
		}
	}
	return 0, nil
}

// TestStartReapsWhenConcurrentCapExceeded 校验并发 Start 在第二次上限检查失败时
// 会 Close 并 Wait 回收刚启动的进程，Unix 下不留下僵尸。
func TestStartReapsWhenConcurrentCapExceeded(t *testing.T) {
	m := NewSessionManager()
	t.Cleanup(m.shutdownEviction)

	oldMem := availableMemoryFn
	availableMemoryFn = func() uint64 { return 1 << 40 }
	t.Cleanup(func() { availableMemoryFn = oldMem })

	// 预检查时还差一个名额。
	for i := 0; i < maxSessions-1; i++ {
		id := fmt.Sprintf("s%d", i)
		m.items[id] = &Session{ID: id, subs: map[chan Event]struct{}{}, pty: &stubPty{}, state: "running"}
	}
	spy := &reapSpyPTY{waitDone: make(chan struct{})}
	oldStart := sessionStartPTY
	sessionStartPTY = func(command, workdir string, cols, rows int) (ptyHost, error) {
		// 模拟另一个并发 Start 在预检查与插入检查之间占掉最后一个名额。
		m.mu.Lock()
		m.items["race-filler"] = &Session{ID: "race-filler", subs: map[chan Event]struct{}{},
			pty: &stubPty{}, state: "running"}
		m.mu.Unlock()
		return spy, nil
	}
	t.Cleanup(func() { sessionStartPTY = oldStart })

	if _, err := m.Start("true", t.TempDir()); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("并发超过上限时应返回错误，实际: %v", err)
	}
	spy.mu.Lock()
	closed := spy.closed
	spy.mu.Unlock()
	if !closed {
		t.Fatal("上限兜底路径应关闭刚启动的 PTY")
	}
	select {
	case <-spy.waitDone:
	case <-time.After(time.Second):
		t.Fatal("上限兜底路径应 Wait 回收进程，避免僵尸")
	}
}
