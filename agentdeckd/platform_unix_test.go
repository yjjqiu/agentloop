//go:build !windows

package main

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestUnixPTYCloseKillsProcessGroup 校验关闭终端时连同 CLI 派生的子进程一起结束，
// 而不是只 Kill 根进程、留下后台测试 / 语言服务继续吃资源。
func TestUnixPTYCloseKillsProcessGroup(t *testing.T) {
	if err := ptyAvailable(); err != nil {
		t.Skipf("当前环境没有 PTY: %v", err)
	}
	// 根 shell 派生一个后台 sleep 并打印它的 pid，随后 wait 保持根进程存活。
	handle, err := startPTY(`sh -c 'sleep 30 & echo $!; wait'`, t.TempDir(), 80, 24)
	if err != nil {
		t.Skipf("启动 PTY 失败: %v", err)
	}
	defer handle.Close()

	pidCh := make(chan int, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := handle.Read(buf)
			if n > 0 {
				fields := strings.Fields(string(buf[:n]))
				for _, field := range fields {
					if pid, convErr := strconv.Atoi(field); convErr == nil && pid > 0 {
						select {
						case pidCh <- pid:
						default:
						}
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var childPID int
	select {
	case childPID = <-pidCh:
	case <-time.After(3 * time.Second):
		t.Skip("没有从 PTY 读到子进程 pid")
	}
	if !processAlive(childPID) {
		t.Skip("子进程在关闭前已退出，跳过")
	}

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭 PTY 失败: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(childPID) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("关闭 PTY 后子进程 %d 仍然存活", childPID)
}

// TestUnixPTYCloseKillsGroupAfterRootExit 覆盖根进程已被 Wait 回收、
// 但同进程组的后台子进程仍存活的场景：Close 不能因 processAlive(root)=false 跳过杀组。
func TestUnixPTYCloseKillsGroupAfterRootExit(t *testing.T) {
	if err := ptyAvailable(); err != nil {
		t.Skipf("当前环境没有 PTY: %v", err)
	}
	handle, err := startPTY(`sh -c 'sleep 30 & echo $!; exit 0'`, t.TempDir(), 80, 24)
	if err != nil {
		t.Skipf("启动 PTY 失败: %v", err)
	}
	defer handle.Close()

	pidCh := make(chan int, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, readErr := handle.Read(buf)
			if n > 0 {
				for _, field := range strings.Fields(string(buf[:n])) {
					if pid, convErr := strconv.Atoi(field); convErr == nil && pid > 0 {
						select {
						case pidCh <- pid:
						default:
						}
						return
					}
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	var childPID int
	select {
	case childPID = <-pidCh:
	case <-time.After(3 * time.Second):
		t.Skip("没有从 PTY 读到子进程 pid")
	}
	// 等根进程真正被 Wait 回收，确保 Close 时 processAlive(rootPID) 为 false。
	_, _ = handle.Wait(context.Background())

	if err := handle.Close(); err != nil {
		t.Fatalf("关闭 PTY 失败: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(childPID) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = killProcessTree(childPID)
	t.Fatalf("根进程退出后关闭 PTY，子进程 %d 仍然存活", childPID)
}
