package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/cli/transport"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// toolsCacheTTL 是本地工具契约缓存有效期（ADR-12 / AC-17）。
const toolsCacheTTL = 10 * time.Minute

type toolsCache struct {
	GatewayURL string              `json:"gateway_url"`
	FetchedAt  time.Time           `json:"fetched_at"`
	Tools      []contract.ToolView `json:"tools"`
}

func (a *App) loadToolsCache(gatewayURL string) (*toolsCache, bool) {
	raw, err := os.ReadFile(a.Store.CachePath())
	if err != nil {
		return nil, false
	}
	var c toolsCache
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, false
	}
	if c.GatewayURL != gatewayURL {
		return nil, false
	}
	if a.Now().Sub(c.FetchedAt) > toolsCacheTTL {
		return nil, false
	}
	return &c, true
}

func (a *App) saveToolsCache(gatewayURL string, tools []contract.ToolView) {
	if a.Store.ConfigDir == "" {
		return
	}
	_ = os.MkdirAll(a.Store.ConfigDir, 0o700)
	b, err := json.Marshal(toolsCache{
		GatewayURL: gatewayURL,
		FetchedAt:  a.Now(),
		Tools:      tools,
	})
	if err != nil {
		return
	}
	_ = os.WriteFile(a.Store.CachePath(), b, 0o600)
}

// findCachedTool 读取本地缓存的工具 schema；若缓存过期则自动拉取一次刷新（ADR-12 / AC-17）。
// 若目标工具不在缓存中（如 AC-01 刚热加载的新工具），返回 nil 让网关侧做权威判定。
func (a *App) findCachedTool(cli *transport.Client, gatewayURL, traceID, toolName string) *contract.ToolView {
	c, fresh := a.loadToolsCache(gatewayURL)
	if !fresh && cli != nil {
		if resp, errEnv := cli.ListTools(bgCtx(), traceID); errEnv == nil && resp != nil {
			a.saveToolsCache(gatewayURL, resp.Tools)
			c = &toolsCache{GatewayURL: gatewayURL, FetchedAt: a.Now(), Tools: resp.Tools}
		}
	}
	if c == nil {
		return nil
	}
	for i := range c.Tools {
		if c.Tools[i].Name == toolName {
			return &c.Tools[i]
		}
	}
	return nil
}

// localPreValidate 使用与网关完全一致的 contract.ValidateParams 做本地预校验（T1.4 DoD）。
func localPreValidate(tv *contract.ToolView, params map[string]any) []contract.FieldErr {
	if tv == nil || len(tv.Params) == 0 {
		return nil
	}
	schema := tv.Params
	if _, hasCursor := params["cursor"]; hasCursor {
		schema = copyRelaxRequired(schema, "start", "end")
	}
	errs, norm := contract.ValidateParams(&contract.Tool{ParamsSchema: schema}, params)
	if len(errs) > 0 {
		return errs
	}
	// 时间跨度预校验（复用 tools.yaml 下发的 max_time_range_hours）
	if tv.Limits.MaxTimeRangeHours > 0 {
		s, ok1 := norm["start"].(string)
		e, ok2 := norm["end"].(string)
		if ok1 && ok2 && s != "" && e != "" {
			st, err1 := time.Parse(time.RFC3339Nano, s)
			en, err2 := time.Parse(time.RFC3339Nano, e)
			if err1 == nil && err2 == nil {
				if !st.Before(en) {
					return []contract.FieldErr{{Field: "start", Code: contract.CodeParamInvalid,
						Constraint: map[string]any{"order": "start < end"}}}
				}
				maxH := time.Duration(tv.Limits.MaxTimeRangeHours) * time.Hour
				if en.Sub(st) > maxH {
					return []contract.FieldErr{{
						Field: "start", Code: contract.CodeTimeRangeExceeded,
						Constraint: map[string]any{"max_time_range_hours": tv.Limits.MaxTimeRangeHours},
						Actual:     map[string]any{"span_hours": en.Sub(st).Hours()},
					}}
				}
			}
		}
	}
	// limit 上限预校验（AC-17：tools.yaml 缩小 max_limit 并缓存刷新后本地立即拦截）
	if tv.Limits.MaxLimit > 0 {
		if l, ok := norm["limit"].(int); ok && l > tv.Limits.MaxLimit {
			return []contract.FieldErr{{
				Field: "limit", Code: contract.CodeParamOutOfRange,
				Constraint: map[string]any{"max": tv.Limits.MaxLimit},
				Actual:     map[string]any{"value": l},
			}}
		}
	}
	return nil
}

func copyRelaxRequired(in map[string]contract.ParamSpec, names ...string) map[string]contract.ParamSpec {
	out := make(map[string]contract.ParamSpec, len(in))
	for k, v := range in {
		out[k] = v
	}
	for _, n := range names {
		if ps, ok := out[n]; ok {
			ps.Required = false
			out[n] = ps
		}
	}
	return out
}

var _ = filepath.Join // 保留便于后续扩展
