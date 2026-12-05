// Package transport 实现 CLI → 网关的 HTTPS/mTLS 传输层（T1.3 / FR-5.3 / FR-5.4）：
// 12s 默认兜底超时、单次生成的 Idempotency-Key、仅对 exit=6(retryable) 有限退避重试（≤1 次）。
package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/cli/credential"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

const (
	// DefaultTimeout 是 CLI 兜底超时（略大于网关 10s，优先拿到服务端结构化超时 JSON）。
	DefaultTimeout = 12 * time.Second
	maxRetryAfter  = 2 * time.Second
	maxRetries     = 1 // T1.3 DoD：仅 exit 6 且最多重试 1 次
)

// Client 是面向网关的 HTTP 客户端。
type Client struct {
	cred    *credential.Resolved
	httpCli *http.Client
	timeout time.Duration
	sleep   func(time.Duration) // 单测可替换为无延迟桩
	verbose io.Writer           // 非空时写诊断到 stderr
}

// New 根据已解析凭据构造 mTLS/HTTPS 客户端。
func New(cred *credential.Resolved, timeout time.Duration, verbose io.Writer) (*Client, *contract.ErrorBody) {
	if cred.GatewayURL == "" {
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).WithMessage("未配置访问网关地址")
	}
	if _, err := url.ParseRequestURI(cred.GatewayURL); err != nil {
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).WithMessage("访问网关地址格式非法")
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cred.AllowInsecure {
		tlsCfg.InsecureSkipVerify = true // ponytail: 仅限本地开发；生产必须校验网关证书
	}
	if cred.CAFile != "" {
		pem, err := os.ReadFile(cred.CAFile)
		if err != nil {
			return nil, contract.NewError(contract.CodeTLSHandshakeFailed).WithMessage("读取网关 CA 证书失败")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, contract.NewError(contract.CodeTLSHandshakeFailed).WithMessage("网关 CA 证书格式非法")
		}
		tlsCfg.RootCAs = pool
	}
	if cred.ClientCert != "" || cred.ClientKey != "" {
		pair, err := tls.LoadX509KeyPair(cred.ClientCert, cred.ClientKey)
		if err != nil {
			return nil, contract.NewError(contract.CodeTLSHandshakeFailed).WithMessage("加载客户端 mTLS 证书失败")
		}
		tlsCfg.Certificates = []tls.Certificate{pair}
	}
	return &Client{
		cred:    cred,
		httpCli: &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg}},
		timeout: timeout,
		sleep:   time.Sleep,
		verbose: verbose,
	}, nil
}

// GenTraceID 生成本地追踪 ID。
func GenTraceID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "tr_" + hex.EncodeToString(b)
}

// genIdempotencyKey 在请求构造时生成且只生成一次（FR-5.4：位于重试循环外）。
func genIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ListTools 调用 GET /v1/tools。
func (c *Client) ListTools(ctx context.Context, traceID string) (*contract.ToolsResponse, *contract.Envelope) {
	u := strings.TrimRight(c.cred.GatewayURL, "/") + "/v1/tools"
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	hreq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, contract.FailEnvelope(traceID, "tools.list", contract.NewError(contract.CodeCLIConfigInvalid))
	}
	c.applyHeaders(hreq, traceID, "")
	resp, err := c.httpCli.Do(hreq)
	if err != nil {
		return nil, contract.FailEnvelope(traceID, "tools.list", classifyTransportErr(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, contract.FailEnvelope(traceID, "tools.list", contract.NewError(contract.CodeNetworkUnreachable))
	}
	if resp.StatusCode != http.StatusOK {
		var env contract.Envelope
		if json.Unmarshal(raw, &env) == nil && env.Error != nil {
			return nil, &env
		}
		return nil, contract.FailEnvelope(traceID, "tools.list", mapHTTPFallback(resp.StatusCode))
	}
	var out contract.ToolsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, contract.FailEnvelope(traceID, "tools.list", contract.NewError(contract.CodeUpstreamUnavailable))
	}
	return &out, nil
}

// Invoke 调用 POST /v1/tools/{tool}:invoke。
// 重试策略：仅 exit_code == 6 (retryable) 按 retry_after_ms 退避重试最多 1 次；
// 超时（exit 3）、参数错（exit 2）、鉴权/权限错（exit 4/5）严禁重试。
func (c *Client) Invoke(ctx context.Context, traceID, tool string, params map[string]any) *contract.Envelope {
	u := strings.TrimRight(c.cred.GatewayURL, "/") + "/v1/tools/" + url.PathEscape(tool) + ":invoke"
	idemKey := genIdempotencyKey() // FR-5.4：重试循环外只生成一次
	payload, err := json.Marshal(map[string]any{"params": params})
	if err != nil {
		return contract.FailEnvelope(traceID, tool, contract.NewError(contract.CodeParamInvalid))
	}

	var last *contract.Envelope
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if c.verbose != nil {
			fmt.Fprintf(c.verbose, "[argus-cli] attempt=%d trace=%s tool=%s url=%s\n", attempt+1, traceID, tool, u)
		}
		reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
		hreq, rerr := http.NewRequestWithContext(reqCtx, http.MethodPost, u, bytes.NewReader(payload))
		if rerr != nil {
			cancel()
			return contract.FailEnvelope(traceID, tool, contract.NewError(contract.CodeCLIConfigInvalid))
		}
		hreq.Header.Set("Content-Type", "application/json")
		c.applyHeaders(hreq, traceID, idemKey)

		resp, doErr := c.httpCli.Do(hreq)
		if doErr != nil {
			cancel()
			return contract.FailEnvelope(traceID, tool, classifyTransportErr(doErr))
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		cancel()
		if readErr != nil {
			return contract.FailEnvelope(traceID, tool, contract.NewError(contract.CodeNetworkUnreachable))
		}

		var env contract.Envelope
		if err := json.Unmarshal(raw, &env); err != nil || (env.OK && env.Data == nil) || (!env.OK && env.Error == nil) {
			env = *contract.FailEnvelope(traceID, tool, mapHTTPFallback(resp.StatusCode))
		}
		last = &env
		if env.OK || env.Error == nil || env.Error.ExitCode != 6 || attempt >= maxRetries {
			return last
		}
		wait := retryDelay(env.Error)
		if c.verbose != nil {
			fmt.Fprintf(c.verbose, "[argus-cli] retryable exit=6, backoff=%v\n", wait)
		}
		c.sleep(wait)
	}
	return last
}

func (c *Client) applyHeaders(req *http.Request, traceID, idemKey string) {
	if c.cred.AgentToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.cred.AgentToken)
	}
	if c.cred.UserToken != "" {
		req.Header.Set("X-Delegated-User-Token", c.cred.UserToken)
	}
	req.Header.Set("X-Trace-ID", traceID)
	req.Header.Set("X-Contract-Version", strconv.Itoa(contract.ContractVersion))
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
}

func retryDelay(e *contract.ErrorBody) time.Duration {
	if e.RetryAfterMS != nil && *e.RetryAfterMS > 0 {
		d := time.Duration(*e.RetryAfterMS) * time.Millisecond
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	for _, fe := range e.Errors {
		if v, ok := fe.Constraint["retry_after_ms"].(float64); ok && v > 0 {
			d := time.Duration(v) * time.Millisecond
			if d > maxRetryAfter {
				return maxRetryAfter
			}
			return d
		}
	}
	return 200 * time.Millisecond
}

func classifyTransportErr(err error) *contract.ErrorBody {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return contract.NewError(contract.CodeQueryTimeout)
	}
	msg := err.Error()
	if strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") || strings.Contains(msg, "certificate") {
		return contract.NewError(contract.CodeTLSHandshakeFailed)
	}
	return contract.NewError(contract.CodeNetworkUnreachable)
}

func mapHTTPFallback(status int) *contract.ErrorBody {
	switch status {
	case http.StatusUnauthorized:
		return contract.NewError(contract.CodeTokenInvalid)
	case http.StatusForbidden:
		return contract.NewError(contract.CodeToolNotAuthorized)
	case http.StatusNotFound:
		return contract.NewError(contract.CodeToolNotFound)
	case http.StatusTooManyRequests:
		return contract.NewError(contract.CodeRateLimited)
	case http.StatusGatewayTimeout, http.StatusRequestTimeout:
		return contract.NewError(contract.CodeQueryTimeout)
	default:
		return contract.NewError(contract.CodeUpstreamUnavailable)
	}
}
