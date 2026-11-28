package main

import (
	"bytes"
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
