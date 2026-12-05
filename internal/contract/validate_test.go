package contract

import (
	"encoding/json"
	"testing"
)

func queryTool() *Tool {
	maxL, minL := 1000, 1
	return &Tool{
		ParamsSchema: map[string]ParamSpec{
			"device": {Type: "string_set", Required: true, MaxItems: 10, Pattern: DeviceNamePattern},
			"start":  {Type: "rfc3339", Required: true},
			"end":    {Type: "rfc3339", Required: true},
			"level":  {Type: "enum_set", Values: []string{"DEBUG", "INFO", "WARN", "ERROR", "FATAL"}},
			"limit":  {Type: "int", Min: &minL, Max: &maxL, Default: "100"},
			"order":  {Type: "enum", Values: []string{"asc", "desc"}, Default: "asc"},
			"keyword": {Type: "plain_text_set", MaxItems: 5, MaxLen: 128},
		},
	}
}

func loadRaw(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestValidateParams_OK(t *testing.T) {
	raw := loadRaw(t, `{"device":["dev-east-01"],"start":"2026-12-03T00:00:00+08:00",
		"end":"2026-12-03T01:00:00+08:00","level":["ERROR"],"keyword":"link"}`)
	errs, norm := ValidateParams(queryTool(), raw)
	if len(errs) != 0 {
		t.Fatalf("应通过校验: %+v", errs)
	}
	if norm["limit"] != 100 || norm["order"] != "asc" {
		t.Errorf("默认值未应用: %+v", norm)
	}
	devs, ok := norm["device"].([]string)
	if !ok || len(devs) != 1 || devs[0] != "dev-east-01" {
		t.Errorf("device 未收敛为 []string: %+v", norm["device"])
	}
	kw, ok := norm["keyword"].([]string) // 单值宽容为单元素集合
	if !ok || len(kw) != 1 || kw[0] != "link" {
		t.Errorf("keyword 单值应宽容为集合: %+v", norm["keyword"])
	}
}

func TestValidateParams_Rejections(t *testing.T) {
	cases := []struct{ name, body, wantField, wantCode string }{
		{"missing-device", `{"start":"2026-12-03T00:00:00+08:00","end":"2026-12-03T01:00:00+08:00"}`, "device", "PARAM_MISSING"},
		{"unknown-param", `{"device":["a1"],"start":"2026-12-03T00:00:00+08:00","end":"2026-12-03T01:00:00+08:00","hack":1}`, "hack", "PARAM_UNKNOWN"},
		{"bad-pattern", `{"device":["../etc"],"start":"2026-12-03T00:00:00+08:00","end":"2026-12-03T01:00:00+08:00"}`, "device", "PARAM_INVALID"},
		{"limit-over", `{"device":["a1"],"start":"2026-12-03T00:00:00+08:00","end":"2026-12-03T01:00:00+08:00","limit":1001}`, "limit", "PARAM_OUT_OF_RANGE"},
		{"bad-enum", `{"device":["a1"],"start":"2026-12-03T00:00:00+08:00","end":"2026-12-03T01:00:00+08:00","level":["TRACE"]}`, "level", "PARAM_INVALID"},
		{"bad-time", `{"device":["a1"],"start":"昨天","end":"2026-12-03T01:00:00+08:00"}`, "start", "PARAM_INVALID"},
		{"too-many-devices", `{"device":["d1","d2","d3","d4","d5","d6","d7","d8","d9","d10","d11"],"start":"2026-12-03T00:00:00+08:00","end":"2026-12-03T01:00:00+08:00"}`, "device", "PARAM_OUT_OF_RANGE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			errs, _ := ValidateParams(queryTool(), loadRaw(t, c.body))
			found := false
			for _, e := range errs {
				if e.Field == c.wantField && e.Code == c.wantCode {
					found = true
				}
			}
			if !found {
				t.Fatalf("期望 %s/%s，实际 %+v", c.wantField, c.wantCode, errs)
			}
		})
	}
}
