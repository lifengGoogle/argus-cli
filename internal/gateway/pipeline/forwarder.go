package pipeline

import (
	"context"
	"net/http"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/gateway/registry"
)

// Forwarder 是生产用转发器：按配置构建 mTLS（或开发态明文）HTTP 客户端。
type Forwarder struct {
	f *forwarder
}

// NewForwarder 按网关配置构建转发器（边界 2 客户端侧）。
func NewForwarder(gw *registry.Gateway) (*Forwarder, error) {
	if gw.Executor.AllowInsecure {
		fw, err := newForwarderTLS("", "", "", true)
		if err != nil {
			return nil, err
		}
		return &Forwarder{f: fw}, nil
	}
	fw, err := newForwarderTLS(gw.Executor.CAFile, gw.Executor.CertFile, gw.Executor.KeyFile, false)
	if err != nil {
		return nil, err
	}
	return &Forwarder{f: fw}, nil
}

// Invoke 实现 Deps.Forward 签名。
func (fd *Forwarder) Invoke(ctx context.Context, endpoint string, req contract.ExecuteRequest, timeoutMs int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
	return fd.f.invoke(ctx, endpoint, req, timeoutMs)
}

// ListenAndServe 阻塞服务。生产环境建议在网关前置 LB 终止外部 TLS；
// 网关与 CLI 之间的 mTLS（边界 1 客户端证书校验）在 LB→网关为直通模式时生效。
func (s *Server) ListenAndServe(addr string) error {
	hs := &http.Server{Addr: addr, Handler: s, ReadHeaderTimeout: 5 * time.Second}
	s.httpSrv = hs
	return hs.ListenAndServe()
}

// Close 优雅关闭（SIGTERM 时调用）。
func (s *Server) Close() error {
	if s.httpSrv != nil {
		return s.httpSrv.Close()
	}
	return nil
}
