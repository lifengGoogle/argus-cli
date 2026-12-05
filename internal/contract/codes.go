package contract

// 全部错误码常量（与 errors.json 键一一对应；contract-check 测试保证一致性）。
const (
	CodeOK = ""

	// exit 1 local_error
	CodeNetworkUnreachable    = "NETWORK_UNREACHABLE"
	CodeTLSHandshakeFailed    = "TLS_HANDSHAKE_FAILED"
	CodeCredentialNotFound    = "CREDENTIAL_NOT_FOUND"
	CodeCredentialStoreError  = "CREDENTIAL_STORE_ERROR"
	CodeCLIConfigInvalid      = "CLI_CONFIG_INVALID"

	// exit 2 invalid_argument
	CodeParamMissing      = "PARAM_MISSING"
	CodeParamInvalid      = "PARAM_INVALID"
	CodeParamUnknown      = "PARAM_UNKNOWN"
	CodeParamOutOfRange   = "PARAM_OUT_OF_RANGE"
	CodeTimeRangeExceeded = "TIME_RANGE_EXCEEDED"
	CodeQueryTooBroad     = "QUERY_TOO_BROAD"
	CodeParamConflict     = "PARAM_CONFLICT"

	// exit 3 timeout
	CodeQueryTimeout       = "QUERY_TIMEOUT"
	CodeDownstreamCancelled = "DOWNSTREAM_CANCELLED"

	// exit 4 reauth_required
	CodeTokenExpired        = "TOKEN_EXPIRED"
	CodeTokenInvalid        = "TOKEN_INVALID"
	CodeTokenRevoked        = "TOKEN_REVOKED"
	CodeUserContextMissing  = "USER_CONTEXT_MISSING"
	CodeRefreshNotAvailable = "REFRESH_NOT_AVAILABLE"

	// exit 5 forbidden
	CodeDeviceNotAuthorized = "DEVICE_NOT_AUTHORIZED"
	CodeToolNotAuthorized   = "TOOL_NOT_AUTHORIZED"
	CodeTimeWindowDenied    = "TIME_WINDOW_DENIED"
	CodeAgentSuspended      = "AGENT_SUSPENDED"

	// exit 6 retryable
	CodeRateLimited         = "RATE_LIMITED"
	CodeConcurrencyLimited  = "CONCURRENCY_LIMITED"
	CodeCircuitOpen         = "CIRCUIT_OPEN"
	CodeUpstreamUnavailable = "UPSTREAM_UNAVAILABLE"
	CodeExecutorOverloaded  = "EXECUTOR_OVERLOADED"
	CodeSourceUnreachable   = "SOURCE_UNREACHABLE" // 二期 ADR-16：ssh/跳板瞬时不可达，可重试

	// exit 7 not_found
	CodeToolNotFound              = "TOOL_NOT_FOUND"
	CodeToolDisabled              = "TOOL_DISABLED"
	CodeDeviceNotFound            = "DEVICE_NOT_FOUND"
	CodeLogSourceUnavail          = "LOG_SOURCE_UNAVAILABLE"
	CodeLogFormatUnsupported      = "LOG_FORMAT_UNSUPPORTED"
	CodeContractVersionUnsupported = "CONTRACT_VERSION_UNSUPPORTED"

	// exit 8 needs_approval
	CodeApprovalRequired = "APPROVAL_REQUIRED"
)
