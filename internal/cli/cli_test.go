package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/cli/credential"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

func testApp(t *testing.T, env map[string]string) (*App, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errb bytes.Buffer
	app := &App{
		Stdout: &out,
		Stderr: &errb,
		Store: &credential.Store{
			ConfigDir: t.TempDir(),
			Getenv:    func(k string) string { return env[k] },
		},
		Now: func() time.Time { return time.Date(2026, 12, 3, 12, 0, 0, 0, time.FixedZone("CST", 8*3600)) },
	}
	return app, &out, &errb
}

// TestHelpAndVersion_SelfDescribeEntries GAP-02：help / --help / -h / --version 四种入口均 exit 0、
// 单行合法 JSON、stderr 为空（AC-15 约束同样适用于帮助输出）。
func TestHelpAndVersion_SelfDescribeEntries(t *testing.T) {
	cases := [][]string{
		{"help"},
		{"--help"},
		{"-h"},
		{"--version"},
		{"query", "--help"}, // 子命令前全局 help flag 优先
	}
	for _, args := range cases {
		app, out, errb := testApp(t, nil)
		code := app.Run(args)
		if code != 0 {
			t.Errorf("%v: 期望 exit 0，实际 %d: %s", args, code, out.String())
		}
		if errb.Len() != 0 {
			t.Errorf("%v: stderr 应为空，实际 %q", args, errb.String())
		}
		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		if len(lines) != 1 {
			t.Errorf("%v: stdout 应为单行 JSON，实际 %d 行", args, len(lines))
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
			t.Errorf("%v: 非法 JSON: %v", args, err)
			continue
		}
		if args[0] == "--version" {
			// --version 与 version 等价，输出版本探针结构（无 ok 字段属预期）；版本号经 ldflags 注入，断言取运行时生效值
			if m["version"] != contract.EffectiveVersion() || m["contract_version"] != float64(1) {
				t.Errorf("--version 应与 version 等价: %s", lines[0])
			}
			continue
		}
		if m["ok"] != true {
			t.Errorf("%v: 帮助输出应 ok=true", args)
		}
		if _, ok := m["commands"]; !ok {
			t.Errorf("帮助输出应包含 commands 列表: %s", lines[0])
		}
	}
	// 裸调用与未知子命令的错误提示应引导到 help
	app, out, _ := testApp(t, nil)
	if code := app.Run(nil); code != 2 || !strings.Contains(out.String(), "help") {
		t.Errorf("裸调用应 exit 2 且提示 help: %d %s", code, out.String())
	}
}

// TestUnknownFlag_Exit2ValidJSONNoStderr T1.1 DoD：未知 flag → exit 2 + 单行合法 JSON + stderr 为空。
func TestUnknownFlag_Exit2ValidJSONNoStderr(t *testing.T) {
	app, out, errb := testApp(t, nil)
	code := app.Run([]string{"query", "--not-a-flag"})
	if code != 2 {
		t.Fatalf("期望 exit 2，实际 %d: %s", code, out.String())
	}
	if errb.Len() != 0 {
		t.Errorf("stderr 应为空，实际 %q", errb.String())
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("stdout 应为单行 JSON，实际 %d 行", len(lines))
	}
	var env contract.Envelope
	if err := json.Unmarshal([]byte(lines[0]), &env); err != nil || env.OK || env.Error.ExitCode != 2 {
		t.Fatalf("非法错误信封: %v %s", err, out.String())
	}
}

// TestHeadlessAuthLogin_IdempotentNoop T1.6 DoD：headless 下 auth login 立即 exit 0。
func TestHeadlessAuthLogin_IdempotentNoop(t *testing.T) {
	app, out, errb := testApp(t, map[string]string{
		credential.EnvGatewayURL: "https://gw.local",
		credential.EnvAgentToken: "tok-a",
		credential.EnvUserToken:  "tok-u",
	})
	code := app.Run([]string{"auth", "login"})
	if code != 0 || errb.Len() != 0 {
		t.Fatalf("headless login 应 exit 0 无 stderr: code=%d out=%s err=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), `"noop":true`) {
		t.Errorf("应标记 noop: %s", out.String())
	}
}

// TestDryRun_SinceSugar T1.6：--since 相对时间糖 + --dry-run 不发起网络请求。
func TestDryRun_SinceSugar(t *testing.T) {
	app, out, _ := testApp(t, nil)
	code := app.Run([]string{"query", "--dry-run", "--device", "dev-east-01", "--since", "1h", "--min-level", "WARN"})
	if code != 0 {
		t.Fatalf("dry-run 期望 exit 0，实际 %d: %s", code, out.String())
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	params := m["params"].(map[string]any)
	if params["start"] != "2026-12-03T11:00:00+08:00" || params["end"] != "2026-12-03T12:00:00+08:00" {
		t.Errorf("--since 1h 换算错误: %+v", params)
	}
	if params["min_level"] != "WARN" {
		t.Errorf("min_level 丢失: %+v", params)
	}
}

// TestLocalPreValidation_ZeroNetworkCall T1.4 DoD：缓存命中且本地校验失败时，零网络请求直返 exit 2。
func TestLocalPreValidation_ZeroNetworkCall(t *testing.T) {
	var invokeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tools" {
			minL, maxL := 1, 500
			_ = json.NewEncoder(w).Encode(contract.ToolsResponse{
				SchemaVersion: contract.SchemaVersion, OK: true, TraceID: "tr_t",
				Tools: []contract.ToolView{{
					Name:   "argus.query",
					Limits: contract.Limits{MaxLimit: 500, MaxTimeRangeHours: 24},
					Params: map[string]contract.ParamSpec{
						"device": {Type: "string_set", Required: true, Pattern: contract.DeviceNamePattern},
						"start":  {Type: "rfc3339", Required: true},
						"end":    {Type: "rfc3339", Required: true},
						"limit":  {Type: "int", Min: &minL, Max: &maxL},
					},
				}},
			})
			return
		}
		invokeHits.Add(1)
		w.WriteHeader(500)
	}))
	defer srv.Close()

	app, out, _ := testApp(t, map[string]string{
		credential.EnvGatewayURL: srv.URL,
		credential.EnvAgentToken: "a",
		credential.EnvUserToken:  "u",
	})
	// 先拉一次工具缓存
	if code := app.Run([]string{"tools"}); code != 0 {
		t.Fatalf("tools 失败: %d %s", code, out.String())
	}
	out.Reset()
	// 传超限 limit=800（缓存 max_limit=500）→ 本地直接拒绝，不打 invoke 端点
	code := app.Run([]string{"query", "--device", "dev-east-01",
		"--start", "2026-12-03T00:00:00+08:00", "--end", "2026-12-03T01:00:00+08:00", "--limit", "800"})
	if code != 2 {
		t.Fatalf("期望本地预校验 exit 2，实际 %d: %s", code, out.String())
	}
	if invokeHits.Load() != 0 {
		t.Fatalf("本地预校验失败不得发起 invoke 请求，实际发起 %d 次", invokeHits.Load())
	}
}
