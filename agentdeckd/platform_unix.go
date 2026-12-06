//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/creack/pty"
)

// —— Linux / macOS 平台实现：POSIX PTY、sh 包装、npm 全局目录 ——

// unixPTY 把 creack/pty 的句柄 + 子进程包装成统一的 ptyHost。
type unixPTY struct {
	cmd  *exec.Cmd
	file *os.File
}

func (p *unixPTY) Read(b []byte) (int, error)  { return p.file.Read(b) }
func (p *unixPTY) Write(b []byte) (int, error) { return p.file.Write(b) }

// PID 返回终端根进程号。
func (p *unixPTY) PID() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// Resize 调整 PTY 窗口大小。
func (p *unixPTY) Resize(cols, rows int) error {
	return pty.Setsize(p.file, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

// Wait 等待子进程退出，返回退出码。
func (p *unixPTY) Wait(ctx context.Context) (uint32, error) {
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return 0, nil
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return uint32(exit.ExitCode()), err
		}
		return 1, err
	case <-ctx.Done():
		return 1, ctx.Err()
	}
}

// Close 先结束整个进程组（CLI 派生的测试 / 语言服务等子进程），再关闭 PTY。
// 只 Kill 根进程会留下忽略 SIGHUP 或换了进程组的后代，长期吃 CPU / 占项目锁。
// 注意：不能用 processAlive(rootPID) 作为是否杀组的前提——Wait 回收根进程后
// 该进程可能已经不存活，但它所在的进程组仍可能有后代，必须继续尝试 kill(-pgid)。
func (p *unixPTY) Close() error {
	if p.cmd.Process != nil {
		_ = killProcessTree(p.cmd.Process.Pid)
	}
	return p.file.Close()
}

// startPTY 用 /bin/sh 启动命令，并把 stdio 接到伪终端。
func startPTY(command, workdir string, cols, rows int) (ptyHost, error) {
	cmd := exec.Command("/bin/sh", "-c", "exec "+command)
	cmd.Dir = workdir
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	file, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	if err != nil {
		return nil, err
	}
	return &unixPTY{cmd: cmd, file: file}, nil
}

// ptyAvailable 检查系统是否有可用的伪终端。
func ptyAvailable() error {
	if _, err := os.Stat("/dev/ptmx"); err != nil {
		return fmt.Errorf("当前系统没有可用的 PTY（/dev/ptmx）")
	}
	return nil
}

// wrapCommand 在 POSIX 下不需要改命令，保留给 startPTY 的对称调用。
func wrapCommand(command string) string { return command }

// quoteArgForShell 按 POSIX sh 的双引号规则引用单个参数。
// 只放行安全字符集，其余一律用双引号包裹；双引号内反引号、$ 仍会触发命令替换，
// 所以包裹前要先转义反斜杠（必须最先）、双引号、$ 和反引号。
func quoteArgForShell(s string) string {
	if s == "" {
		return `""`
	}
	safe := true
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_@%+=:,./-", r):
		default:
			safe = false
		}
		if !safe {
			break
		}
	}
	if safe {
		return s
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, `$`, `\$`)
	s = strings.ReplaceAll(s, "`", "\\`")
	return `"` + s + `"`
}

// hideWindow 在 POSIX 下没有意义。
func hideWindow(_ *exec.Cmd) {}

// versionProbeCommand 构造 <cli> --version 的探测命令。
func versionProbeCommand(ctx context.Context, path string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Dir = filepath.Dir(path)
	return cmd
}

// installCommand 构造 CLI 安装 / 更新命令。
func installCommand(ctx context.Context, task jobTask) *exec.Cmd {
	if task.self {
		cmd := exec.CommandContext(ctx, task.exe, task.updateArgs...)
		cmd.Dir = filepath.Dir(task.exe)
		return cmd
	}
	cmd := exec.CommandContext(ctx, task.npm, "install", "-g", task.pkg+"@latest", "--no-fund", "--no-audit")
	cmd.Dir = filepath.Dir(task.npm)
	return cmd
}

// isExeFile 在 POSIX 下按执行权限判断。
func isExeFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

// processAlive 判断 pid 对应的进程是否还在。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// killProcessTree 结束进程组（启动时用 detachProcess 设了 Setpgid）。
func killProcessTree(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("无效的进程号")
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err == nil {
		return nil
	}
	return syscall.Kill(pid, syscall.SIGKILL)
}

// detachProcess 让子进程独立成组，便于连同子进程一起结束。
func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// pathExtensions 在 POSIX 下不靠扩展名找可执行文件。
func pathExtensions() []string {
	return []string{""}
}

// extraBinDirs 返回 PATH 之外还要扫的目录。
func extraBinDirs() []string {
	dirs := []string{"/usr/local/bin", "/usr/bin"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".bun", "bin"),
		)
	}
	if nvmBin := os.Getenv("NVM_BIN"); nvmBin != "" {
		dirs = append(dirs, nvmBin)
	}
	return dirs
}

// npmGlobalRoots 返回所有存在的 npm 全局 node_modules 目录（NPM_CONFIG_PREFIX 优先，
// 其次 nvm / 用户级 prefix 等）。同时装过多套 Node 时只取第一个会漏判。
func npmGlobalRoots() []string {
	var candidates []string
	if prefix := strings.TrimSpace(os.Getenv("NPM_CONFIG_PREFIX")); prefix != "" {
		candidates = append(candidates, filepath.Join(prefix, "lib", "node_modules"))
	}
	candidates = append(candidates, "/usr/local/lib/node_modules", "/usr/lib/node_modules")
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".npm-global", "lib", "node_modules"),
			filepath.Join(home, ".local", "lib", "node_modules"),
		)
		if matches, err := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "lib", "node_modules")); err == nil {
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			candidates = append(candidates, matches...)
		}
	}
	return existingDirs(candidates)
}

// npmGlobalRoot 返回第一个存在的 npm 全局 node_modules 目录。
func npmGlobalRoot() string {
	roots := npmGlobalRoots()
	if len(roots) == 0 {
		return ""
	}
	return roots[0]
}

// npmBinDir 把 npm 全局 node_modules 目录换算成全局可执行文件目录。
// POSIX 下 node_modules 在 <prefix>/lib/node_modules，可执行文件在 <prefix>/bin，差两级。
func npmBinDir(root string) string {
	return filepath.Clean(filepath.Join(filepath.Dir(root), "..", "bin"))
}
