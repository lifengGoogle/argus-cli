// Package ssh 是二期 ssh 接入的 Source 实现（ADR-15/18/19/20）。
//
// 安全模型四重收敛（§5.1）：
//  1. 命令模板固定：仅 4 条硬编码模板（stat/ls/cat/tail），无自由字符串拼接；
//  2. 参数来源唯一：路径/端口/用户全部来自已校验配置表，永不来自请求/游标/网关字段；
//  3. 字符集白名单：路径仅 [A-Za-z0-9._/-]（构建期校验），天然排除 shell 元字符；
//  4. 包裹与终止：单引号包裹 + `--` 终止符；tail 偏移量为整数格式化，非字符串直传。
//
// 主机身份：指纹固定（SHA256:...），变更 = 拒绝（绝不 TOFU）。跳板（1 层，direct 模式）
// 进程内 ProxyJump：逐段独立指纹与凭据，跳板不落目标机私钥。bastion-api 模式待 Q-5a 协议，
// 构建期 fail-fast（见 executor 配置校验）。
//
// 治理面（§5.8/§8）：设备/跳板双层配额满载立即拒绝（不排队，ADR-10）；跳板级快速失败
// （连续 3 次连接失败 → 30s 直拒，认证/指纹不计入）；接入错误指标 + endpoint_hash 结构化日志。
package ssh

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/lifengGoogle/argus-cli/internal/executor/source"
)

// Options 是单台 ssh 设备的接入参数（全部来自已校验配置表）。
type Options struct {
	Device         string
	Host           string
	Port           int
	User           string
	Root           string // 已合并校验：远端路径 = Root + "/" + RemotePath（Registry Ref.Path）
	IdentityFile   string
	HostKeySHA256  string
	ConnectTimeout time.Duration // 0 → direct 3s / via 5s
	MaxConns       int           // 单设备并发上限（默认 1）
	Via            *ViaOptions   // nil = 直连
}

// ViaOptions 是 1 层跳板参数（direct 模式）。
type ViaOptions struct {
	Host          string
	Port          int
	User          string
	IdentityFile  string
	HostKeySHA256 string
	MaxConns      int // 跳板聚合配额（默认 4，ADR-19）
}

var (
	// pool 全局共享：相同链路特征（via+host+port+user+key+指纹）的设备复用连接（§5.4，握手贵）。
	// ponytail: 进程级单例池；多实例隔离需求出现时改为 per-registry transport。
	gMu     sync.Mutex
	gPools  = map[string]*pooledClient{}
	gViaSem = map[string]chan struct{}{}
	idleTTL = 60 * time.Second

	// 跳板级快速失败（ADR-19 §5.8）：单态关闭/打开 + 固定冷却，重启清零。
	viaFailThreshold = 3
	viaCooldown      = 30 * time.Second
	gViaBreakers     = map[string]*viaBreaker{}
)

type viaBreaker struct {
	mu     sync.Mutex
	consec int
	openAt time.Time
}

// allow 报告该跳板当前是否可发起建连（Open 且未过冷却 → 立即拒绝，不拨号）。
func (b *viaBreaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.consec >= viaFailThreshold && time.Since(b.openAt) < viaCooldown {
		return false
	}
	if b.consec >= viaFailThreshold {
		b.consec = 0 // 冷却已过：放行探测，失败将重新累计
	}
	return true
}

func (b *viaBreaker) reportFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.consec++
	if b.consec >= viaFailThreshold {
		b.openAt = time.Now()
	}
}

func (b *viaBreaker) reportSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.consec = 0
}

func (b *viaBreaker) isOpen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.consec >= viaFailThreshold && time.Since(b.openAt) < viaCooldown
}

type pooledClient struct {
	c       *ssh.Client
	bastion *ssh.Client // 非 nil = 经跳板
	last    time.Time
}

// Source 是单台 ssh 设备的只读接入（D-3：二期仅单文件）。
type Source struct {
	opts      Options
	signer    ssh.Signer
	viaSigner ssh.Signer
	devSem    chan struct{}
}

// New 构建 ssh Source；身份文件在此读取解析（配置期已校验存在与权限）。
func New(o Options) (*Source, error) {
	if o.Port == 0 {
		o.Port = 22
	}
	if o.MaxConns <= 0 {
		o.MaxConns = 1
	}
	signer, err := loadSigner(o.IdentityFile)
	if err != nil {
		return nil, err
	}
	s := &Source{opts: o, signer: signer, devSem: make(chan struct{}, o.MaxConns)}
	if o.Via != nil {
		if o.Via.Port == 0 {
			o.Via.Port = 22
		}
		if o.Via.MaxConns <= 0 {
			o.Via.MaxConns = 4
		}
		s.viaSigner, err = loadSigner(o.Via.IdentityFile)
		if err != nil {
			return nil, err
		}
		gMu.Lock()
		if _, ok := gViaSem[viaSig(o)]; !ok {
			gViaSem[viaSig(o)] = make(chan struct{}, o.Via.MaxConns)
		}
		if _, ok := gViaBreakers[viaSig(o)]; !ok {
			gViaBreakers[viaSig(o)] = &viaBreaker{}
		}
		gMu.Unlock()
	}
	return s, nil
}

func loadSigner(path string) (ssh.Signer, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: 读取私钥失败: %v", source.ErrAuth, err)
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: 私钥解析失败: %v", source.ErrAuth, err)
	}
	return signer, nil
}

func fingerprint(key ssh.PublicKey) string {
	sum := sha256.Sum256(key.Marshal())
	return "SHA256:" + base64.StdEncoding.EncodeToString(sum[:])
}

func hostKeyCallback(expect string) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if fingerprint(key) != expect {
			// §5.3：指纹变更 = 拒绝，绝不自动接受；对外与「源不可用」同构（AC-22）
			return fmt.Errorf("%w: host key fingerprint mismatch", source.ErrHostKeyMismatch)
		}
		return nil
	}
}

func clientCfg(user string, signer ssh.Signer, expectFp string, timeout time.Duration) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: hostKeyCallback(expectFp),
		Timeout:         timeout,
		// BatchMode 等价：仅公钥认证，无密码/交互回退（§5.3）
	}
}

// classifyDialErr 归类建连错误。
// ponytail: P2-4——认证失败靠 x/crypto 错误文本匹配（"unable to authenticate"），
// 上游改文案会退化为可重试；x/crypto 未暴露类型化判定，升级到类型化 API 时移除本注释。
func classifyDialErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, source.ErrHostKeyMismatch) {
		return err
	}
	msg := err.Error()
	if strings.Contains(msg, "unable to authenticate") || strings.Contains(msg, "permission denied") {
		return fmt.Errorf("%w: %v", source.ErrAuth, err)
	}
	return fmt.Errorf("%w: %v", source.ErrUnreachable, err)
}

// endpointHash / viaHash：拓扑标识只以 sha256 前 8 位出现在日志与指标（S-9，防拓扑泄露）。
func (s *Source) endpointHash() string {
	sum := sha256.Sum256([]byte(net.JoinHostPort(s.opts.Host, fmt.Sprint(s.opts.Port))))
	return fmt.Sprintf("%x", sum[:4])
}

func viaSig(o Options) string {
	v := o.Via
	sum := sha256.Sum256([]byte(fmt.Sprintf("via|%s|%d|%s|%s|%s", v.Host, v.Port, v.User, v.IdentityFile, v.HostKeySHA256)))
	return fmt.Sprintf("%x", sum[:8])
}

func (s *Source) viaHash() string {
	if s.opts.Via == nil {
		return ""
	}
	return viaSig(s.opts)
}

// observeSourceError 指标计数 + endpoint_hash 结构化日志（P1-4 / S-9）。
func (s *Source) observeSourceError(reason string, elapsed time.Duration) {
	source.DefaultMetrics.Inc(fmt.Sprintf("executor_source_errors_total{access=%q,reason=%q}", source.AccessSSH, reason))
	source.LogSourceEvent(s.opts.Device, source.AccessSSH, s.endpointHash(), s.viaHash(), reason, "", elapsed)
}

// dialChain 建立整条链路（direct 或 经 1 层跳板的 direct-tcpip，ADR-18）。
func (s *Source) dialChain(ctx context.Context) (*pooledClient, error) {
	timeout := s.opts.ConnectTimeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	if s.opts.Via != nil {
		timeout = 5 * time.Second // 含跳板整链上限（§5.5）
	}
	type result struct {
		pc  *pooledClient
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v := s.opts.Via
		if v == nil {
			addr := net.JoinHostPort(s.opts.Host, fmt.Sprint(s.opts.Port))
			c, err := ssh.Dial("tcp", addr, clientCfg(s.opts.User, s.signer, s.opts.HostKeySHA256, timeout))
			if err != nil {
				ch <- result{err: classifyDialErr(err)}
				return
			}
			ch <- result{pc: &pooledClient{c: c, last: time.Now()}}
			return
		}
		// 第 1 段：跳板（独立指纹 + 独立凭据）
		bAddr := net.JoinHostPort(v.Host, fmt.Sprint(v.Port))
		bc, err := ssh.Dial("tcp", bAddr, clientCfg(v.User, s.viaSigner, v.HostKeySHA256, timeout))
		if err != nil {
			ch <- result{err: classifyDialErr(err)}
			return
		}
		// 第 2 段：经 direct-tcpip 隧道到目标机；目标机指纹仍独立校验（端到端固定）
		tAddr := net.JoinHostPort(s.opts.Host, fmt.Sprint(s.opts.Port))
		tconn, err := bc.Dial("tcp", tAddr)
		if err != nil {
			bc.Close()
			ch <- result{err: fmt.Errorf("%w: 跳板隧道建立失败: %v", source.ErrUnreachable, err)}
			return
		}
		conn, chans, reqs, err := ssh.NewClientConn(tconn, tAddr, clientCfg(s.opts.User, s.signer, s.opts.HostKeySHA256, timeout))
		if err != nil {
			bc.Close()
			tconn.Close()
			ch <- result{err: classifyDialErr(err)}
			return
		}
		ch <- result{pc: &pooledClient{c: ssh.NewClient(conn, chans, reqs), bastion: bc, last: time.Now()}}
	}()
	start := time.Now()
	select {
	case <-ctx.Done():
		s.observeSourceError("unreachable", time.Since(start))
		return nil, fmt.Errorf("%w: 建连超预算 %v", source.ErrUnreachable, timeout)
	case r := <-ch:
		if r.err != nil {
			// ADR-19：仅连接类失败计入跳板快速失败；认证/指纹不计入（必须每次被看到）
			if s.opts.Via != nil && errors.Is(r.err, source.ErrUnreachable) {
				gMu.Lock()
				br := gViaBreakers[viaSig(s.opts)]
				gMu.Unlock()
				br.reportFailure()
				source.DefaultMetrics.SetGauge(
					fmt.Sprintf("executor_via_breaker_state{via_hash=%q}", s.viaHash()),
					boolToGauge(br.isOpen()))
			}
			s.observeSourceError(reasonOf(r.err), time.Since(start))
			return nil, r.err
		}
		if s.opts.Via != nil {
			gMu.Lock()
			gViaBreakers[viaSig(s.opts)].reportSuccess()
			gMu.Unlock()
			source.DefaultMetrics.SetGauge(
				fmt.Sprintf("executor_via_breaker_state{via_hash=%q}", s.viaHash()), 0)
		}
		return r.pc, nil
	}
}

func boolToGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// reasonOf 把哨兵错误映射为指标 reason 标签（§8.1 枚举）。
func reasonOf(err error) string {
	switch {
	case errors.Is(err, source.ErrAuth):
		return "auth"
	case errors.Is(err, source.ErrHostKeyMismatch):
		return "hostkey"
	case errors.Is(err, source.ErrNotFound):
		return "notfound"
	case errors.Is(err, source.ErrBusy):
		return "busy"
	case errors.Is(err, source.ErrIsDir):
		return "is_dir"
	case errors.Is(err, source.ErrUnreachable):
		return "unreachable"
	default:
		return "io"
	}
}

func poolKey(o Options) string {
	v := ""
	if o.Via != nil {
		v = viaSig(o)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("pool|%s|%s|%d|%s|%s|%s", v, o.Host, o.Port, o.User, o.IdentityFile, o.HostKeySHA256)))
	return fmt.Sprintf("%x", sum[:8])
}

// getClient 取池内连接（惰性空闲回收 60s；连接级错误由调用方 evict，§5.4）。
func (s *Source) getClient(ctx context.Context) (*pooledClient, error) {
	key := poolKey(s.opts)
	gMu.Lock()
	pc, ok := gPools[key]
	if ok && time.Since(pc.last) > idleTTL {
		closePooled(pc)
		delete(gPools, key)
		ok = false
	}
	if ok {
		pc.last = time.Now()
		gMu.Unlock()
		return pc, nil
	}
	gMu.Unlock()

	pc, err := s.dialChain(ctx)
	if err != nil {
		return nil, err
	}
	gMu.Lock()
	gPools[key] = pc
	gMu.Unlock()
	return pc, nil
}

func evictPool(o Options) {
	key := poolKey(o)
	gMu.Lock()
	if pc, ok := gPools[key]; ok {
		closePooled(pc)
		delete(gPools, key)
	}
	gMu.Unlock()
}

func closePooled(pc *pooledClient) {
	pc.c.Close()
	if pc.bastion != nil {
		pc.bastion.Close()
	}
}

// quotePath 单引号包裹 + 转义（防御性；构建期白名单已排除引号）。
func quotePath(p string) string {
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

// remoteStream 是带取消传播与会话回收的远端读流。
// 配额（设备 + 跳板）随流生命周期持有：Close 时释放（P1-1 语义：限的是在飞命令并发）。
type remoteStream struct {
	sess     *ssh.Session
	rc       io.Reader // session stdout pipe（随 session 关闭而 EOF）
	stderr   string    // 有界捕获（≤8KB），用于非零退出分类（P2-3）
	done     chan error
	evict    func()
	release  func()
	once     sync.Once
	closeMul sync.Once
}

func (r *remoteStream) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if err != nil && err != io.EOF {
		r.once.Do(func() { r.evict() }) // 连接级错误：坏连接不入池复用（§5.4）
	}
	return n, err
}

func (r *remoteStream) Close() error {
	r.closeMul.Do(func() {
		if r.release != nil {
			r.release()
		}
	})
	return r.sess.Close()
}

// finish 等待命令退出，返回 exit status 与有界 stderr。
func (r *remoteStream) finish() (int, string, error) {
	werr := <-r.done
	if werr == nil {
		return 0, r.stderr, nil
	}
	var ee *ssh.ExitError
	if errors.As(werr, &ee) {
		return ee.ExitStatus(), r.stderr, nil
	}
	return -1, r.stderr, werr
}

// exec 执行一条模板命令，返回 stdout 流。配额随流生命周期持有（Close 时释放，P1-1）。
// 调用方必须读完后调用 finish() 并 Close()（Close 关 session 并释放配额）。
func (s *Source) exec(ctx context.Context, cmd string) (io.ReadCloser, func() (int, string, error), error) {
	start := time.Now()
	// 设备配额 + 跳板聚合配额：满载立即拒绝，不排队（P1-1 / ADR-10 / ADR-19）
	release := func() {}
	if s.opts.Via != nil {
		gMu.Lock()
		vsem := gViaSem[viaSig(s.opts)]
		gMu.Unlock()
		select {
		case vsem <- struct{}{}:
			source.DefaultMetrics.SetGauge(
				fmt.Sprintf("executor_via_conns{via_hash=%q,state=%q}", s.viaHash(), "busy"),
				float64(len(vsem)))
			prev := release
			release = func() {
				<-vsem
				source.DefaultMetrics.SetGauge(
					fmt.Sprintf("executor_via_conns{via_hash=%q,state=%q}", s.viaHash(), "busy"),
					float64(len(vsem)))
				prev()
			}
		default:
			source.DefaultMetrics.Inc(fmt.Sprintf("executor_source_errors_total{access=%q,reason=%q}", source.AccessSSH, "busy"))
			return nil, nil, fmt.Errorf("%w: 跳板配额已满", source.ErrBusy)
		}
	}
	select {
	case s.devSem <- struct{}{}:
		prev := release
		release = func() { <-s.devSem; prev() }
	default:
		release()
		source.DefaultMetrics.Inc(fmt.Sprintf("executor_source_errors_total{access=%q,reason=%q}", source.AccessSSH, "busy"))
		return nil, nil, fmt.Errorf("%w: 设备并发已满", source.ErrBusy)
	}
	fail := func(err error) (io.ReadCloser, func() (int, string, error), error) {
		release()
		s.observeSourceError("unreachable", time.Since(start))
		return nil, nil, err
	}

	// 跳板快速失败（P1-2/ADR-19）：Open 期内直接拒绝，不发起建连
	if s.opts.Via != nil {
		gMu.Lock()
		br := gViaBreakers[viaSig(s.opts)]
		gMu.Unlock()
		if !br.allow() {
			s.observeSourceError("via_breaker_open", time.Since(start))
			return fail(fmt.Errorf("%w: 跳板连续失败保护中，请稍后重试", source.ErrUnreachable))
		}
	}

	pc, err := s.getClient(ctx)
	if err != nil {
		return fail(err)
	}
	sess, err := pc.c.NewSession()
	if err != nil {
		evictPool(s.opts) // 连接已死：剔除并让下次重建
		return fail(fmt.Errorf("%w: %v", source.ErrUnreachable, err))
	}
	stdout, perr := sess.StdoutPipe()
	if perr != nil {
		sess.Close()
		evictPool(s.opts)
		return fail(fmt.Errorf("%w: %v", source.ErrUnreachable, perr))
	}
	stderr, _ := sess.StderrPipe()
	if err := sess.Start(cmd); err != nil {
		sess.Close()
		evictPool(s.opts)
		return fail(fmt.Errorf("%w: %v", source.ErrUnreachable, err))
	}
	rs := &remoteStream{sess: sess, rc: stdout, done: make(chan error, 1), evict: func() { evictPool(s.opts) }, release: release}
	done := rs.done
	go func() {
		// stderr 有界捕获（P2-3）：用于非零退出分类，不再无脑丢弃；不落日志明文
		b, _ := io.ReadAll(io.LimitReader(stderr, 8<<10))
		rs.stderr = string(b)
		done <- sess.Wait()
	}()
	go func() {
		<-ctx.Done()
		sess.Close() // 取消传播：关 session 释放远端与池（AC-25）；配额经 Close 释放
	}()
	return struct {
		io.Reader
		io.Closer
	}{rs, rs}, rs.finish, nil
}

// classifyExit 按远端退出码 + 有界 stderr 分类非零退出（P2-3）。
func classifyExit(exit int, stderr string) error {
	if strings.Contains(stderr, "No such file") {
		return source.ErrNotFound
	}
	if strings.Contains(stderr, "Permission denied") {
		return source.ErrAuth
	}
	return fmt.Errorf("%w: 远端命令退出码 %d", source.ErrUnreachable, exit)
}

// readAll 读取小结果（stat/ls）。ctx 取消 → 返回 ctx.Err（textlog 归类 timeout，ADR-16 表）。
func (s *Source) readAll(ctx context.Context, cmd string) ([]byte, error) {
	rc, finish, err := s.exec(ctx, cmd)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, err
	}
	defer rc.Close()
	out, rerr := io.ReadAll(bufio.NewReaderSize(rc, 64*1024))
	exit, stderr, werr := finish()
	if werr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		s.observeSourceError("unreachable", 0)
		return nil, fmt.Errorf("%w: %v", source.ErrUnreachable, werr)
	}
	if exit != 0 {
		cerr := ctx.Err()
		if cerr != nil {
			return nil, cerr
		}
		s.observeSourceError(reasonOf(classifyExit(exit, stderr)), 0)
		return nil, classifyExit(exit, stderr)
	}
	_ = rerr
	return out, nil
}

// ---- source.Source 实现 ----

func (s *Source) Stat(ctx context.Context, ref source.Ref) (source.FileInfo, error) {
	// P2-1：LC_ALL=C 强制 %F 英文输出（远端中文 locale 下「目录」会静默失效）
	out, err := s.readAll(ctx, fmt.Sprintf("LC_ALL=C stat -c '%%s %%Y %%F' -- %s", quotePath(ref.Path)))
	if err != nil {
		return source.FileInfo{}, err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 3 {
		return source.FileInfo{}, fmt.Errorf("%w: stat 输出非法", source.ErrUnreachable)
	}
	var size, mtime int64
	if _, e1 := fmt.Sscanf(fields[0], "%d", &size); e1 != nil {
		return source.FileInfo{}, fmt.Errorf("%w: stat size 非法", source.ErrUnreachable)
	}
	if _, e2 := fmt.Sscanf(fields[1], "%d", &mtime); e2 != nil {
		return source.FileInfo{}, fmt.Errorf("%w: stat mtime 非法", source.ErrUnreachable)
	}
	return source.FileInfo{
		Size:    size,
		ModTime: time.Unix(mtime, 0),
		IsDir:   fields[2] == "directory",
	}, nil
}

// List 二期 D-3：ssh 仅支持单文件，目录接入明确不支持（Entry.Files 对目录不会走到这里之外的路径）。
func (s *Source) List(_ context.Context, _ source.Ref) ([]source.Ref, error) {
	return nil, fmt.Errorf("%w: ssh 接入二期仅支持单文件（D-3）", source.ErrIsDir)
}

func (s *Source) Open(ctx context.Context, ref source.Ref, offset int64) (io.ReadCloser, error) {
	var cmd string
	if offset <= 0 {
		cmd = fmt.Sprintf("cat -- %s", quotePath(ref.Path))
	} else {
		// tail -c +N 从第 N 字节起（1 基）→ 0 基偏移 offset 即 +offset+1；整数格式化，非字符串直传
		cmd = fmt.Sprintf("tail -c +%d -- %s", offset+1, quotePath(ref.Path))
	}
	rc, _, err := s.exec(ctx, cmd)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
	}
	return rc, err
}

func (s *Source) Close() error {
	key := poolKey(s.opts)
	gMu.Lock()
	pc, ok := gPools[key]
	if ok {
		closePooled(pc)
		delete(gPools, key)
	}
	gMu.Unlock()
	return nil
}
