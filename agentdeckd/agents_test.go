//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestQuoteArgForShell 检查 POSIX 下的引用结果是双引号包裹且特殊字符已转义。
func TestQuoteArgForShell(t *testing.T) {
	cases := []struct {
		name string
		arg  string
		want string
	}{
		{"安全字符不加引号", "plain-arg_1@2%+=:,./", "plain-arg_1@2%+=:,./"},
		{"空字符串", "", `""`},
		{"空格", "hello world", `"hello world"`},
		{"双引号", `say "hi"`, `"say \"hi\""`},
		{"反斜杠", `a\b`, `"a\\b"`},
		{"美元符号", "$HOME", `"\$HOME"`},
		{"反引号", "`x`", "\"\\`x\\`\""},
		{"中文", "中文参数", `"中文参数"`},
	}
	for _, tc := range cases {
		if got := quoteArgForShell(tc.arg); got != tc.want {
			t.Errorf("%s: quoteArgForShell(%q) = %q, want %q", tc.name, tc.arg, got, tc.want)
		}
	}
}

// TestQuoteArgShellRoundTrip 把参数经 quoteArg 拼进 /bin/sh 命令，
// 用 printf %s 回显，验证参数原样到达、不触发命令替换、不报语法错误。
func TestQuoteArgShellRoundTrip(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh 不可用，跳过 shell 往返测试")
	}
	cases := []struct {
		name string
		arg  string
	}{
		{"空格", "hello world"},
		{"双引号", `say "hi"`},
		{"反斜杠", `C:\Users\test\bin`},
		{"美元变量", "$HOME/secret"},
		{"命令替换", "$(echo pwned)"},
		{"成对反引号", "`echo pwned`"},
		{"奇数反引号（事故复现）", "即使只有一个反引号 ` 也不能让 shell 报 EOF"},
		{"成对反引号（事故复现）", "执行 `direction-router@1` 方案"},
		{"中文", "中文参数，含全角标点。"},
		{"空字符串", ""},
		{"制表符与换行", "a\tb\nc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command("/bin/sh", "-c", "printf '%s' "+quoteArg(tc.arg)).Output()
			if err != nil {
				t.Fatalf("sh 执行失败（命令为 %q）: %v", quoteArg(tc.arg), err)
			}
			if got := string(out); got != tc.arg {
				t.Errorf("参数没有原样到达：got %q, want %q（命令为 %q）", got, tc.arg, quoteArg(tc.arg))
			}
		})
	}
}

// TestQuoteArgSafeCharacters 确认白名单内的字符不会被多余的引号包裹。
func TestQuoteArgSafeCharacters(t *testing.T) {
	for _, arg := range []string{"claude", "--dangerously-skip-permissions", "/usr/local/bin/node", "a=b:c,d.e%f+g@h_i-j"} {
		if got := quoteArg(arg); got != arg {
			t.Errorf("quoteArg(%q) = %q, 安全字符不应加引号", arg, got)
		}
	}
	if got := quoteArg(""); got != `""` {
		t.Errorf("quoteArg(\"\") = %q, want %q", got, `""`)
	}
	if !strings.ContainsAny(quoteArg("a b"), `"`) {
		t.Errorf("含空格的参数应被双引号包裹，got %q", quoteArg("a b"))
	}
}
