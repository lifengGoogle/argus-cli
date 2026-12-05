package contract

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestErrorsJSON 校验 errors.json 内部一致性（§3.4 硬约束 1）。
func TestErrorsJSON(t *testing.T) {
	var f ErrorsFile
	if err := json.Unmarshal(errorsJSON, &f); err != nil {
		t.Fatalf("errors.json 解析失败: %v", err)
	}
	if len(f.Exits) != 9 {
		t.Fatalf("exit 应为 9 类，实际 %d", len(f.Exits))
	}
	if len(f.Codes) != 36 {
		t.Fatalf("错误码应为 36 个，实际 %d", len(f.Codes))
	}
	seen := map[string]bool{}
	for _, d := range f.Codes {
		if seen[d.Code] {
			t.Errorf("错误码 %q 重复", d.Code)
		}
		seen[d.Code] = true
		want, ok := ExitForClass(d.Class)
		if !ok {
			t.Errorf("错误码 %q 的 class %q 不在 exits 表中", d.Code, d.Class)
			continue
		}
		if want != d.ExitCode {
			t.Errorf("错误码 %q: class=%q 应对应 exit=%d，实际 %d", d.Code, d.Class, want, d.ExitCode)
		}
		if strings.Contains(d.Message, "--") {
			// D3：面向 Agent 的消息禁止出现 CLI flag 形式
			t.Errorf("错误码 %q 的 message 含 \"--\": %q", d.Code, d.Message)
		}
	}
}

// TestGoldenFiles 校验 golden 信封可被 Envelope 反序列化且满足不变量（§3.4 硬约束 3/4）。
func TestGoldenFiles(t *testing.T) {
	files, err := filepath.Glob("../../testdata/golden/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("找不到 golden 文件: %v", err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var env Envelope
			if err := json.Unmarshal(data, &env); err != nil {
				t.Fatalf("反序列化失败: %v", err)
			}
			if err := env.Validate(); err != nil {
				t.Fatalf("信封不变量违反: %v", err)
			}
			if !env.OK && env.Error != nil {
				exit, ok := ExitForClass(env.Error.Class)
				if !ok || exit != env.Error.ExitCode {
					t.Errorf("golden %s: class/exit 与 errors.json 不一致", f)
				}
			}
		})
	}
}

// TestNewErrorMapping 抽查 ADR-4 的 1:1 映射与构造函数。
func TestNewErrorMapping(t *testing.T) {
	cases := []struct {
		code string
		want int
	}{
		{"QUERY_TIMEOUT", 3},
		{"TOKEN_EXPIRED", 4},
		{"DEVICE_NOT_AUTHORIZED", 5},
		{"RATE_LIMITED", 6},
		{"TOOL_NOT_FOUND", 7},
		{"APPROVAL_REQUIRED", 8},
	}
	for _, c := range cases {
		e := NewError(c.code)
		if e.ExitCode != c.want {
			t.Errorf("%s: exit=%d 期望 %d", c.code, e.ExitCode, c.want)
		}
	}
	defer func() {
		if r := recover(); r == nil {
			t.Error("未定义错误码应 panic（程序员错误，需在测试期暴露）")
		}
	}()
	NewError("NOT_A_REAL_CODE")
}

// TestDirection 依赖方向硬约束（§2.3）：contract 不依赖任何 internal 包与 os。
func TestDirection(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(src), "\n") {
			if strings.Contains(line, "github.com/lifengGoogle/argus-cli/internal") {
				t.Errorf("%s: contract 禁止依赖 internal 包: %s", e.Name(), line)
			}
		}
	}
}

// TestSkillMD_ErrorCodesMatchErrorsJSON §3.4 硬约束 2 / AC-02：SKILL.md 引用的错误码集合 == errors.json 键集合。
func TestSkillMD_ErrorCodesMatchErrorsJSON(t *testing.T) {
	raw, err := os.ReadFile("../../connector/SKILL.md")
	if err != nil {
		t.Fatalf("读取 connector/SKILL.md 失败: %v", err)
	}
	re := regexp.MustCompile("`([A-Z][A-Z0-9_]{3,})`")
	matches := re.FindAllStringSubmatch(string(raw), -1)
	ignore := map[string]bool{
		"DEBUG": true, "INFO": true, "WARN": true, "ERROR": true, "FATAL": true,
		"ARGUS_GATEWAY_URL": true, "ARGUS_AGENT_TOKEN": true, "ARGUS_USER_TOKEN": true,
	}
	inDoc := map[string]bool{}
	for _, m := range matches {
		if ignore[m[1]] {
			continue
		}
		inDoc[m[1]] = true
	}
	defs := AllErrorDefs()
	for _, d := range defs {
		if !inDoc[d.Code] {
			t.Errorf("errors.json 中的错误码 %q 未在 connector/SKILL.md 中记录", d.Code)
		}
	}
	for code := range inDoc {
		if _, ok := ErrorDefOf(code); !ok {
			t.Errorf("connector/SKILL.md 引用了 errors.json 中不存在的错误码 %q", code)
		}
	}
}

func ExampleEnvelope_marshal() {
	env := OKEnvelope("tr_demo", "argus.query",
		&QueryData{Device: []string{"dev-east-01"}, Items: []Item{}},
		&Meta{Count: 0, Limit: 100, Order: "asc", Redaction: Redaction{Hits: 0, Rules: []string{}}})
	b, _ := json.Marshal(env)
	fmt.Println(string(b))
	// Output: {"schema_version":"1","ok":true,"trace_id":"tr_demo","tool":"argus.query","data":{"device":["dev-east-01"],"items":[]},"meta":{"count":0,"limit":100,"order":"asc","truncated":false,"truncated_side":"","next_cursor":"","scanned_lines":0,"scanned_bytes":0,"parse_errors":0,"data_freshness_ts":"","redaction":{"hits":0,"rules":[]},"latency_ms":0,"upstream_ms":0,"gateway_ms":0},"error":null}
}
