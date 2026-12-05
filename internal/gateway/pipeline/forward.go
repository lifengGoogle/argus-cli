package pipeline

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// forwarder 负责网关 → executor 的 mTLS 调用（T3.6）。测试可注入 fake。
type forwarder struct {
	client *http.Client
}

func newForwarderTLS(caFile, certFile, keyFile string, insecure bool) (*forwarder, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case insecure:
		tlsCfg.InsecureSkipVerify = true // ponytail: 仅限本地开发，生产必须配置 CA
	case caFile != "":
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("读取 executor CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("executor CA 解析失败")
		}
		tlsCfg.RootCAs = pool
	}
	if certFile != "" && keyFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("加载网关客户端证书: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{pair}
	}
	return &forwarder{client: &http.Client{
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}}, nil
}

// invoke 调用 executor 并返回响应。status=0 表示传输层失败（连接错误等）。
func (f *forwarder) invoke(ctx context.Context, endpoint string, req contract.ExecuteRequest, timeoutMs int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
	if timeoutMs <= 0 {
		return nil, 0, &contract.ExecuteError{Code: contract.CodeQueryTimeout, Message: "剩余超时预算不足"}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	body, err := json.Marshal(req)
	if err != nil {
		return nil, 0, &contract.ExecuteError{Code: contract.CodeInternal, Message: "请求序列化失败"}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, &contract.ExecuteError{Code: contract.CodeInternal, Message: "请求构造失败"}
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("X-Trace-ID", req.TraceID)
	hreq.Header.Set("X-Timeout-Ms", strconv.FormatInt(timeoutMs, 10))

	hresp, err := f.client.Do(hreq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, 0, &contract.ExecuteError{Code: contract.CodeQueryTimeout, Message: "查询超时"}
		}
		return nil, 0, &contract.ExecuteError{Code: contract.CodeInternal, Message: "连接 executor 失败"}
	}
	defer hresp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(hresp.Body, 64<<20))
	if err != nil {
		return nil, hresp.StatusCode, &contract.ExecuteError{Code: contract.CodeInternal, Message: "读取响应失败"}
	}
	if hresp.StatusCode != http.StatusOK {
		var e contract.ExecuteError
		_ = json.Unmarshal(raw, &e)
		if e.Code == "" {
			e.Code = contract.CodeInternal
			e.Message = "executor 非法响应"
		}
		return nil, hresp.StatusCode, &e
	}
	var ok contract.ExecuteSuccess
	if err := json.Unmarshal(raw, &ok); err != nil {
		return nil, hresp.StatusCode, &contract.ExecuteError{Code: contract.CodeInternal, Message: "响应 JSON 非法"}
	}
	return &ok, hresp.StatusCode, nil
}

// mapExecutorError 按 §3.3 错误映射表把 executor 响应转为信封错误。
// 返回 breakerAction: +1 计失败 / 0 中性 / -1 成功。
func mapExecutorError(status int, ee *contract.ExecuteError) *contract.ErrorBody {
	var code string
	switch {
	case status == 0 && ee.Code == contract.CodeQueryTimeout:
		code = contract.CodeQueryTimeout
	case status == 0:
		code = contract.CodeUpstreamUnavailable
	default:
		switch ee.Code {
		case contract.CodeQueryTooBroad, contract.CodeParamInvalid,
			contract.CodeDeviceNotFound, contract.CodeLogSourceUnavail,
			contract.CodeLogFormatUnsupported:
			code = ee.Code // 透传，code 已在 errors.json 中
		case contract.CodeQueryTimeout:
			code = contract.CodeQueryTimeout
		case contract.CodeConcurrencyLimited:
			code = contract.CodeConcurrencyLimited
		default:
			switch status {
			case http.StatusRequestTimeout, http.StatusGatewayTimeout:
				code = contract.CodeQueryTimeout
			case http.StatusTooManyRequests:
				code = contract.CodeRateLimited
			case http.StatusServiceUnavailable:
				code = contract.CodeExecutorOverloaded
			default:
				code = contract.CodeUpstreamUnavailable
			}
		}
	}
	return contract.NewError(code)
}

// breakerAction 按 ADR-10 归类熔断动作：-1 成功 / 0 中性 / +1 计失败。
func breakerAction(status int, ee *contract.ExecuteError) int {
	if ee == nil {
		return -1
	}
	switch {
	case status == 0 && ee.Code == contract.CodeQueryTimeout:
		return 0 // 超时不计入
	case status == 0:
		return 1 // 连接失败计入
	}
	switch ee.Code {
	case contract.CodeQueryTimeout, contract.CodeConcurrencyLimited, contract.CodeRateLimited:
		return 0 // ADR-10：504/503/429 不计入
	case contract.CodeQueryTooBroad, contract.CodeParamInvalid,
		contract.CodeDeviceNotFound, contract.CodeLogSourceUnavail, contract.CodeLogFormatUnsupported:
		return 0 // 调用方错误不计入
	default:
		return 1 // 500 等计入
	}
}
