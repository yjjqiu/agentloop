package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// npmTestLayout 按各平台的 npm 布局建一个临时 prefix：
// POSIX 是 <prefix>/lib/node_modules + <prefix>/bin，Windows 是 <prefix>/node_modules + <prefix>。
func npmTestLayout(t *testing.T) (prefix, root, binDir string) {
	t.Helper()
	prefix = t.TempDir()
	if runtime.GOOS == "windows" {
		root = filepath.Join(prefix, "node_modules")
		binDir = prefix
	} else {
		root = filepath.Join(prefix, "lib", "node_modules")
		binDir = filepath.Join(prefix, "bin")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("创建 node_modules: %v", err)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("创建 bin: %v", err)
	}
	return prefix, root, binDir
}

// TestIsNpmManaged 覆盖两种容易混淆的安装：
// npm 包提供的 bin（应判为 npm 管理）和原生安装器放在同一个 bin 目录里的入口（不是）。
func TestIsNpmManaged(t *testing.T) {
	prefix, root, binDir := npmTestLayout(t)
	t.Setenv("NPM_CONFIG_PREFIX", prefix)

	pkgDir := filepath.Join(root, "@scope", "tool")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("创建包目录: %v", err)
	}
	entry := filepath.Join(pkgDir, "cli.js")
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatalf("写入包入口: %v", err)
	}

	npmBin := filepath.Join(binDir, "tool")
	nativeBin := filepath.Join(binDir, "native-tool")
	if runtime.GOOS == "windows" {
		npmBin += ".cmd"
		if err := os.WriteFile(npmBin, []byte("@ECHO off\r\nnode \"%dp0%\\node_modules\\@scope\\tool\\cli.js\" %*\r\n"), 0o644); err != nil {
			t.Fatalf("写入 npm shim: %v", err)
		}
		nativeBin += ".cmd"
		if err := os.WriteFile(nativeBin, []byte("@ECHO off\r\n\"%dp0%\\native.exe\" %*\r\n"), 0o644); err != nil {
			t.Fatalf("写入原生 shim: %v", err)
		}
	} else {
		if err := os.Symlink(entry, npmBin); err != nil {
			t.Fatalf("创建 npm 符号链接: %v", err)
		}
		nativeTarget := filepath.Join(prefix, "share", "native-tool", "1.0.0")
		if err := os.MkdirAll(filepath.Dir(nativeTarget), 0o755); err != nil {
			t.Fatalf("创建原生安装目录: %v", err)
		}
		if err := os.WriteFile(nativeTarget, nil, 0o755); err != nil {
			t.Fatalf("写入原生二进制: %v", err)
		}
		if err := os.Symlink(nativeTarget, nativeBin); err != nil {
			t.Fatalf("创建原生符号链接: %v", err)
		}
	}

	checker := NewVersionChecker()
	if !checker.IsNpmManaged(npmBin) {
		t.Errorf("%s 是 npm 包提供的 bin，应判断为 npm 管理", npmBin)
	}
	if checker.IsNpmManaged(nativeBin) {
		t.Errorf("%s 是原生安装，不应判断为 npm 管理", nativeBin)
	}
	if checker.IsNpmManaged(filepath.Join(t.TempDir(), "elsewhere", "tool")) {
		t.Error("npm bin 目录之外的路径不应判断为 npm 管理")
	}

	// 大文件按原生二进制处理，不去读内容找 node_modules。
	bigBin := filepath.Join(binDir, "big-tool")
	if err := os.WriteFile(bigBin, make([]byte, npmShimMaxSize+1), 0o755); err != nil {
		t.Fatalf("写入大二进制: %v", err)
	}
	if checker.IsNpmManaged(bigBin) {
		t.Errorf("%s 超过 shim 大小，应判断为非 npm 管理", bigBin)
	}
}

func TestNativeInstallHome(t *testing.T) {
	home := filepath.Join("home", "ubuntu")
	cases := []struct {
		exe  string
		want string
	}{
		{filepath.Join(home, ".local", "bin", "claude"), home},
		{filepath.Join(home, ".local", "bin", "claude.exe"), home},
		{filepath.Join("/usr", "local", "bin", "claude"), ""},
		{filepath.Join(home, ".local", "claude"), ""},
		{filepath.Join(home, ".bun", "bin", "opencode"), home},
		{filepath.Join(home, ".pi", "bin", "pi"), ""},
	}
	for _, tc := range cases {
		if got := nativeInstallHome(tc.exe); got != tc.want {
			t.Errorf("nativeInstallHome(%q) = %q，期望 %q", tc.exe, got, tc.want)
		}
	}
}

func TestSelfUpdateEnv(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "")
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("读取用户 home 失败: %v", err)
	}
	tmp := t.TempDir()
	exe := filepath.Join(tmp, ".local", "bin", "claude")
	env := selfUpdateEnv(exe, map[string]string{"CLAUDE_CONFIG_DIR": "$HOME"})
	if len(env) != 4 {
		t.Fatalf("应覆盖 HOME / USERPROFILE / XDG_CACHE_HOME 并展开 extra，实际 %v", env)
	}
	if env[0] != "HOME="+tmp {
		t.Errorf("HOME 覆盖值不对: %v", env)
	}
	if env[1] != "USERPROFILE="+tmp {
		t.Errorf("USERPROFILE 覆盖值不对: %v", env)
	}
	if want := "XDG_CACHE_HOME=" + filepath.Join(userHome, ".cache"); env[2] != want {
		t.Errorf("XDG_CACHE_HOME 应为 %q，实际 %q", want, env[2])
	}
	if want := "CLAUDE_CONFIG_DIR=" + userHome; env[3] != want {
		t.Errorf("$HOME 应展开成原 HOME %q，实际 %q", want, env[3])
	}
	if env := selfUpdateEnv(filepath.Join("/usr", "local", "bin", "claude"), nil); env != nil {
		t.Errorf("非用户级安装目录不应覆盖环境，实际 %v", env)
	}
}

func TestMergeEnv(t *testing.T) {
	got := mergeEnv([]string{"PATH=/bin", "HOME=/data/home", "USERPROFILE=C:\\Users\\x"}, "HOME=/home/ubuntu", "USERPROFILE=/home/ubuntu")
	want := []string{"PATH=/bin", "HOME=/home/ubuntu", "USERPROFILE=/home/ubuntu"}
	if len(got) != len(want) {
		t.Fatalf("mergeEnv 结果 %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mergeEnv 结果 %v，期望 %v", got, want)
		}
	}
}
