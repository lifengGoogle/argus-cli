package contract

// 契约版本常量（ADR-4 / §3.1）。变更须走 CR 并同步四处：CLI、网关、executor、Connector。
const (
	// CLIVersion 是 argus-cli 二进制版本。
	CLIVersion = "0.1.0"
	// SchemaVersion 是响应信封的 schema 版本（§3.4，固定 "1"）。
	SchemaVersion = "1"
	// ContractVersion 是当前契约版本，随 X-Contract-Version 头传输。
	ContractVersion = 1
	// MinSupportedContract 是网关仍兼容的最旧契约版本。
	MinSupportedContract = 1
)
