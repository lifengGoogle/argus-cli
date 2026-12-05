// Package server 提供 /internal/v1/execute mTLS 服务端（T2.1）：
// 有界 Worker Pool（满载立即 503，不排队不积压）+ 超时取消传播（FR-5.6）。
package server

import (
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
	"sync"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/executor/adapter/textlog"
	"github.com/lifengGoogle/argus-cli/internal/executor/source"
)

// maxBodyBytes 是请求体上限（参数集很小，256KB 足够）。
const maxBodyBytes = 256 << 10

// Server 是 executor HTTP 服务。
type Server struct {
	Q     *textlog.Querier
	pool  chan struct{}
	addrs string
	qmu   sync.RWMutex // 守护 Q：SIGHUP 热重载时原子换新（ADR-17），在飞查询持旧引用不受影响
}

// New 构造 server；workers 为有界并发池容量。
func New(q *textlog.Querier, workers int) *Server {
	return &Server{Q: q, pool: make(chan struct{}, workers)}
}

// SetQuerier 热重载接入配置（S-7/ADR-17）：新请求走新 Registry；在飞查询持旧引用自然 draining。
func (s *Server) SetQuerier(q *textlog.Querier) {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	s.Q = q
}

// querier 返回当前查询器。
func (s *Server) querier() *textlog.Querier {
	s.qmu.RLock()
	defer s.qmu.RUnlock()
	return s.Q
}

// Handler 返回 executor 的 HTTP 端点：/internal/v1/execute 与 /metrics（S-9 最小可观测）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/v1/execute", s.handleExecute)
	mux.HandleFunc("/metrics", handleMetrics)
	return mux
}

// handleMetrics 输出接入层指标（P1-4/S-9 最小集：source_errors_total / via_breaker_state / via_conns）。
// executor 仅监听内网地址，与 gateway 不同，这里不做网段白名单。
func handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = io.WriteString(w, source.DefaultMetrics.Text())
}

func (s *Server) handleExecute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, contract.CodeParamInvalid, "仅支持 POST")
		return
	}
	// 满载立即拒绝（ADR-10：不排队；503 CONCURRENCY_LIMITED 不计入网关熔断）
	select {
	case s.pool <- struct{}{}:
		defer func() { <-s.pool }()
	default:
		writeErr(w, http.StatusServiceUnavailable, contract.CodeConcurrencyLimited, "并发已满")
		return
	}

	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var req contract.ExecuteRequest
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, contract.CodeParamInvalid, "请求体 JSON 非法")
		return
	}

	ctx := r.Context()
	if d := remainingDeadline(r, req); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}

	ok, execErr := s.querier().Execute(ctx, req)
	if execErr != nil {
		writeErr(w, statusFor(execErr.Code), execErr.Code, execErr.Message)
		return
	}
	if ok.Items == nil {
		ok.Items = []contract.LogEntry{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ok)
}

// remainingDeadline 取 X-Timeout-Ms 与请求体绝对 deadline 的较小者（秒级回退）。
func remainingDeadline(r *http.Request, req contract.ExecuteRequest) time.Duration {
	var d time.Duration = 0
	if hs := r.Header.Get("X-Timeout-Ms"); hs != "" {
		if ms, err := strconv.ParseInt(hs, 10, 64); err == nil && ms > 0 {
			d = time.Duration(ms) * time.Millisecond
		}
	}
	if req.DeadlineUnixMS > 0 {
		abs := time.Until(time.UnixMilli(req.DeadlineUnixMS))
		if abs <= 0 {
			abs = time.Nanosecond // 已过期，立即超时
		}
		if d == 0 || abs < d {
			d = abs
		}
	}
	return d
}

// statusFor 按 §3.3 错误映射表返回 HTTP 状态（网关侧再转 exit code）。
func statusFor(code string) int {
	switch code {
	case contract.CodeParamInvalid, contract.CodeQueryTooBroad:
		return http.StatusBadRequest
	case contract.CodeDeviceNotFound, contract.CodeLogSourceUnavail:
		return http.StatusNotFound
	case contract.CodeLogFormatUnsupported:
		return http.StatusConflict
	case contract.CodeQueryTimeout:
		return http.StatusGatewayTimeout
	case contract.CodeConcurrencyLimited:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(contract.ExecuteError{Code: code, Message: msg})
}

// TLSConfig 构建 mTLS 服务端配置：校验客户端证书链且 CN 必须等于 clientCN（边界 2）。
func TLSConfig(certFile, keyFile, caFile, clientCN string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("加载服务端证书: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("读取客户端 CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("客户端 CA 解析失败")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		VerifyConnection: func(cs tls.ConnectionState) error {
			for _, c := range cs.PeerCertificates {
				if c.Subject.CommonName == clientCN {
					return nil
				}
			}
			return errors.New("客户端证书 CN 不在白名单")
		},
	}, nil
}

// ListenAndServe 启动服务；tlsCfg 为 nil 时纯 HTTP（仅限本地开发）。
func (s *Server) ListenAndServe(addr string, tlsCfg *tls.Config) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         tlsCfg,
	}
	if tlsCfg == nil {
		return srv.ListenAndServe()
	}
	return srv.ListenAndServeTLS("", "")
}
