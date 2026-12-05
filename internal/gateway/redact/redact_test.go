package redact

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "redaction.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestLoadProfile_RepoConfig 仓库配置可加载，且样本日志的 5 类敏感字段全部命中（T3.7 golden 回归的 M0 子集）。
func TestLoadProfile_RepoConfig(t *testing.T) {
	p, err := LoadProfile("../../../configs/redaction.yaml", "default-log")
	if err != nil {
		t.Fatalf("configs/redaction.yaml 加载失败: %v", err)
	}
	cases := []struct{ in, mustNotContain string }{
		{"operator phone=13812345678", "13812345678"},
		{"idcard=110101199001011234", "110101199001011234"},
		{"password=ChangeMe123!", "ChangeMe123!"},
		{"Authorization: Bearer eyJhbGciOiJIUzI1NiIs.fake.sig", "eyJhbGciOiJIUzI1NiIs"},
		{"key=AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
		{"token=tok_live_99a8b7c6d5e4f3a2b1", "tok_live_99a8b7c6d5e4f3a2b1"},
	}
	for _, c := range cases {
		out, hits, rules := p.Redact(c.in)
		if hits == 0 {
			t.Errorf("未命中: %q", c.in)
			continue
		}
		if strings.Contains(out, c.mustNotContain) {
			t.Errorf("脱敏后仍含敏感原文: %q -> %q", c.in, out)
		}
		if len(rules) == 0 {
			t.Errorf("命中但规则名为空: %q", c.in)
		}
	}
}

func TestLoadProfile_InvalidRegex(t *testing.T) {
	bad := `
max_input_len: 1024
profiles:
  default-log:
    - name: broken
      pattern: "[unclosed"
      replacement: "x"
`
	if _, err := LoadProfile(writeTemp(t, bad), "default-log"); err == nil {
		t.Fatal("非法正则应当加载失败")
	}
}

func TestLoadProfile_MissingProfile(t *testing.T) {
	ok := `
profiles:
  other:
    - { name: a, pattern: "x", replacement: "y" }
`
	if _, err := LoadProfile(writeTemp(t, ok), "default-log"); err == nil {
		t.Fatal("缺失配置档应报错")
	}
}

func TestRedact_LongInputSkipped(t *testing.T) {
	p := &Profile{Name: "t", MaxInputLen: 100, Rules: []Rule{{Name: "m", re: mustRe(`\d{9}`), Replacement: "X"}}}
	big := strings.Repeat("1", 200)
	out, hits, _ := p.Redact(big)
	if hits != 0 || out != big {
		t.Error("超长输入应跳过脱敏（长度前置防线）")
	}
}

func mustRe(p string) *regexp.Regexp { return regexp.MustCompile(p) }
