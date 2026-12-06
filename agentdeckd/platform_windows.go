//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/UserExistsError/conpty"
)

// —— Windows 平台实现：ConPTY、cmd.exe 包装、npm 全局目录 ——

// ptyStartMu 串行化 ConPTY 启动，保证「启动前后对比子进程」能认准本次的根进程。
var ptyStartMu sync.Mutex

// winPTY 在 conpty 句柄外再记下根进程 pid，用来统计这个终端的资源占用。
type winPTY struct {
	*conpty.ConPty
	pid int
}

func (p *winPTY) PID() int { return p.pid }

// startPTY 用 ConPTY 启动命令。
func startPTY(command, workdir string, cols, rows int) (ptyHost, error) {
	opts := []conpty.ConPtyOption{
		conpty.ConPtyDimensions(cols, rows),
		conpty.ConPtyWorkDir(workdir),
	}
	// conpty 不暴露子进程 pid，只能对比启动前后多出来的直接子进程。
	ptyStartMu.Lock()
	before := childProcessIDs(os.Getpid())
	handle, err := conpty.Start(wrapCommand(command), opts...)
	pid := 0
	if err == nil {
		pid = newChildProcessID(os.Getpid(), before)
	}
	ptyStartMu.Unlock()
	if err != nil {
		return nil, err
	}
	return &winPTY{ConPty: handle, pid: pid}, nil
}

// ptyAvailable 检查系统是否支持 ConPTY。
func ptyAvailable() error {
	if !conpty.IsConPtyAvailable() {
		return fmt.Errorf("当前系统不支持 ConPTY（需要 Windows 10 1809+）")
	}
	return nil
}

// quoteArgForShell 沿用 cmd 的引号约定（Windows 下反斜杠是路径分隔符，
// 不能套用 POSIX 的转义规则）。
func quoteArgForShell(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\n\"&|<>^") {
		return s
	}
	escaped := strings.ReplaceAll(s, `"`, `\"`)
	return `"` + escaped + `"`
}

// wrapCommand 决定怎么把命令交给 ConPTY：
// .exe 直接跑，其余（.cmd/.bat/裸命令）用 cmd.exe /c 包一层。
func wrapCommand(command string) string {
	lower := strings.ToLower(command)
	if strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".com") {
		return command
	}
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = `C:\Windows\System32\cmd.exe`
	}
	return comspec + ` /c ` + command
}

// hideWindow 让后台命令不弹控制台窗口。
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

// versionProbeCommand 构造 <cli> --version 的探测命令。
func versionProbeCommand(ctx context.Context, path string) *exec.Cmd {
	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".com") {
		cmd := exec.CommandContext(ctx, path, "--version")
		hideWindow(cmd)
		return cmd
	}
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = `C:\Windows\System32\cmd.exe`
	}
	cmd := exec.CommandContext(ctx, comspec, "/c", filepath.Base(path), "--version")
	// 用文件名 + 切目录调用，避开 cmd /c 剥引号导致带空格路径失败。
	cmd.Dir = filepath.Dir(path)
	hideWindow(cmd)
	return cmd
}

// installCommand 构造 CLI 安装 / 更新命令。
func installCommand(ctx context.Context, task jobTask) *exec.Cmd {
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = `C:\Windows\System32\cmd.exe`
	}
	// cmd /c 会把整条命令里的首个引号配对剥掉，路径带空格（Program Files）就会失败；
	// 先把工作目录切到可执行文件所在目录，用文件名调用，命令里就不需要引号。
	var cmd *exec.Cmd
	if task.self {
		if isExeFile(task.exe) {
			cmd = exec.CommandContext(ctx, task.exe, task.updateArgs...)
		} else {
			args := append([]string{"/c", filepath.Base(task.exe)}, task.updateArgs...)
			cmd = exec.CommandContext(ctx, comspec, args...)
			cmd.Dir = filepath.Dir(task.exe)
		}
	} else {
		args := []string{"/c", filepath.Base(task.npm), "install", "-g", task.pkg + "@latest", "--no-fund", "--no-audit"}
		cmd = exec.CommandContext(ctx, comspec, args...)
		cmd.Dir = filepath.Dir(task.npm)
	}
	hideWindow(cmd)
	return cmd
}

// isExeFile 判断能否直接启动（.exe/.com），否则要经 cmd /c。
func isExeFile(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".com")
}

// processAlive 判断 pid 对应的进程是否还在（用 tasklist，不引额外依赖）。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	cmd := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/NH")
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	want := strconv.Itoa(pid)
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == want {
			return true
		}
	}
	return false
}

// killProcessTree 结束进程及其子进程。
func killProcessTree(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("无效的进程号")
	}
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	hideWindow(cmd)
	return cmd.Run()
}

// detachProcess 在 Windows 下不需要额外处理，隐藏窗口由 hideWindow 负责。
func detachProcess(_ *exec.Cmd) {}

// pathExtensions 返回按优先级排列的候选扩展名（小写）。
func pathExtensions() []string {
	if raw := strings.TrimSpace(os.Getenv("PATHEXT")); raw != "" {
		exts := make([]string, 0, 4)
		for _, ext := range strings.Split(raw, ";") {
			if ext = strings.ToLower(strings.TrimSpace(ext)); ext != "" {
				exts = append(exts, ext)
			}
		}
		return exts
	}
	return []string{"", ".exe", ".cmd", ".bat"}
}

// extraBinDirs 返回 PATH 之外还要扫的目录（npm 全局、bun 等）。
func extraBinDirs() []string {
	var dirs []string
	if appData := os.Getenv("APPDATA"); appData != "" {
		dirs = append(dirs, filepath.Join(appData, "npm"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs,
			filepath.Join(home, "AppData", "Roaming", "npm"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".local", "bin"),
		)
	}
	return dirs
}

// npmGlobalRoots 返回 Windows 上所有存在的 npm 全局 node_modules 目录。
// NPM_CONFIG_PREFIX（自定义 prefix / 便携版 Node）优先，其余是默认前缀。
func npmGlobalRoots() []string {
	var candidates []string
	if prefix := strings.TrimSpace(os.Getenv("NPM_CONFIG_PREFIX")); prefix != "" {
		candidates = append(candidates, filepath.Join(prefix, "node_modules"))
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		candidates = append(candidates, filepath.Join(appData, "npm", "node_modules"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, "AppData", "Roaming", "npm", "node_modules"))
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
// Windows 下可执行文件和 node_modules 同级（%APPDATA%\npm）。
func npmBinDir(root string) string {
	return filepath.Dir(root)
}
