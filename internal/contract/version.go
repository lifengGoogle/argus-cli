package contract

import (
	"runtime/debug"
	"strings"
)

// 契约版本常量（ADR-4 / §3.1）。变更须走 CR 并同步四处：CLI、网关、executor、Connector。
const (
	// SchemaVersion 是响应信封的 schema 版本（§3.4，固定 "1"）。
	SchemaVersion = "1"
	// ContractVersion 是当前契约版本，随 X-Contract-Version 头传输。
	ContractVersion = 1
	// MinSupportedContract 是网关仍兼容的最旧契约版本。
	MinSupportedContract = 1
)

// 二进制版本三元组（发布流水线以 -ldflags -X 编译期注入）：
// - make build 注入 git describe 值；goreleaser 按 tag 注入；
// - go install / 裸 go build 无注入，运行时经 EffectiveVersion 回退 module 版本。
// 注意：契约号（ContractVersion / SchemaVersion）与本版本号解耦（F-7），发版只动 CLIVersion。
var (
	// CLIVersion 是 argus-cli 二进制语义化版本（不带 v 前缀），无注入时为 "dev"。
	CLIVersion = "dev"
	// BuildCommit 是构建对应的 git commit（短 hash）。
	BuildCommit = "unknown"
	// BuildDate 是构建时间（UTC RFC3339）。
	BuildDate = "unknown"
)

// EffectiveVersion 返回实际生效版本号：ldflags 注入值优先；
// go install 渠道无法注入，回退读 debug.ReadBuildInfo() 的 module 版本（F-3）。
func EffectiveVersion() string {
	if CLIVersion != "dev" {
		return CLIVersion
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			return strings.TrimPrefix(v, "v")
		}
	}
	return "dev"
}
