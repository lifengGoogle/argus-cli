package ssh_test

// 进程内 fake SSH 服务：模拟远端机器的 4 条命令模板（stat/ls/cat/tail，§5.2）与
// direct-tcpip 跳板转发（ADR-18），用于 sshSource 的端到端测试（AC-20/22/24/25/28）。
// 不依赖外部 sshd；密钥在测试进程内生成一次并跨用例共享。

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type testKeys struct {
	hostPEM      []byte
	hostFP       string // SHA256:...
	clientPEM    []byte
	clientSigner ssh.Signer
	clientPub    ssh.PublicKey
}

var (
	keysOnce sync.Once
	keys     testKeys
	keysErr  error
)

func getKeys(t *testing.T) testKeys {
	t.Helper()
	keysOnce.Do(func() {
		hostKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			keysErr = err
			return
		}
		clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			keysErr = err
			return
		}
		keys.hostPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(hostKey)})
		keys.clientPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(clientKey)})
		hostSigner, err := ssh.ParsePrivateKey(keys.hostPEM)
		if err != nil {
			keysErr = err
			return
		}
		clientSigner, err := ssh.ParsePrivateKey(keys.clientPEM)
		if err != nil {
			keysErr = err
			return
		}
		sum := sha256.Sum256(hostSigner.PublicKey().Marshal())
		keys.hostFP = "SHA256:" + base64.StdEncoding.EncodeToString(sum[:])
		keys.clientSigner = clientSigner
		keys.clientPub = clientSigner.PublicKey()
	})
	if keysErr != nil {
		t.Fatalf("生成测试密钥失败: %v", keysErr)
	}
	return keys
}

// fakeSSH 是最小 ssh 服务端：公钥认证 + session exec + 可选 direct-tcpip 转发。
type fakeSSH struct {
	ln       net.Listener
	dir      string         // 远端「日志目录」（真实本机目录，命令直接作用其上）
	forward  string         // 非 空 = 允许 direct-tcpip 转发目标 "host:port"（跳板测试）
	cmdDelay time.Duration  // 每条命令执行前的人为延迟（超时/取消测试用）
	cmdCount map[string]int // 按命令动词计数（AC-24 断言 cat 未发生）
	t        *testing.T     // 跳板诊断日志
	mu       sync.Mutex
	wg       sync.WaitGroup
}

func startFakeSSH(t *testing.T, k testKeys, dir, forward string) *fakeSSH {
	f := startFakeSSHDelay(t, k, dir, forward, 0)
	return f
}

func startFakeSSHDelay(t *testing.T, k testKeys, dir, forward string, delay time.Duration) *fakeSSH {
	t.Helper()
	hostSigner, err := ssh.ParsePrivateKey(k.hostPEM)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(k.clientPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("auth rejected")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSSH{ln: ln, dir: dir, forward: forward, cmdDelay: delay, cmdCount: map[string]int{}, t: t}
	f.wg.Add(1)
	go f.serve(cfg)
	t.Cleanup(func() {
		ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeSSH) addr() string  { return f.ln.Addr().String() }
func (f *fakeSSH) port() int     { p := strings.Split(f.addr(), ":"); return atoiLast(p[len(p)-1]) }
func (f *fakeSSH) count(verb string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cmdCount[verb]
}

func (f *fakeSSH) serve(cfg *ssh.ServerConfig) {
	defer f.wg.Done()
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			sconn, chans, reqs, err := ssh.NewServerConn(c, cfg)
			if err != nil {
				return
			}
			defer sconn.Close()
			go ssh.DiscardRequests(reqs)
			for nc := range chans {
				switch nc.ChannelType() {
				case "session":
					go f.handleSession(nc)
				case "direct-tcpip":
					go f.handleDirect(nc)
				default:
					nc.Reject(ssh.UnknownChannelType, "unsupported")
				}
			}
		}()
	}
}

// handleSession 处理 exec 请求：解析 §5.2 的 4 条模板并在本机目录上执行。
func (f *fakeSSH) handleSession(nc ssh.NewChannel) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" || len(req.Payload) < 4 {
			if req.WantReply {
				req.Reply(false, nil)
			}
			continue
		}
		cmd := string(req.Payload[4:])
		if req.WantReply {
			req.Reply(true, nil)
		}
		exit := f.runCmd(cmd, ch)
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{Code: uint32(exit)}))
		return // 一期语义：单 exec 后关会话
	}
}

func (f *fakeSSH) runCmd(cmd string, w io.Writer) int {
	args := strings.Fields(cmd)
	// 远端 shell 会先消费环境变量前缀（如 LC_ALL=C stat ...），fake 同样跳过
	for len(args) > 0 && strings.Contains(args[0], "=") {
		args = args[1:]
	}
	if len(args) == 0 {
		return 2
	}
	if f.cmdDelay > 0 {
		time.Sleep(f.cmdDelay)
	}
	f.mu.Lock()
	f.cmdCount[args[0]]++
	f.mu.Unlock()
	arg := strings.Trim(args[len(args)-1], "'")

	switch args[0] {
	case "stat": // stat -c '%s %Y %F' -- 'P'
		fi, err := os.Stat(arg)
		if err != nil {
			return 1
		}
		tw := "regular file"
		if fi.IsDir() {
			tw = "directory"
		}
		fmt.Fprintf(w, "%d %d %s", fi.Size(), fi.ModTime().Unix(), tw)
		return 0
	case "ls": // ls -1 -- 'D'
		ents, err := os.ReadDir(arg)
		if err != nil {
			return 1
		}
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".log") {
				fmt.Fprintln(w, e.Name())
			}
		}
		return 0
	case "cat": // cat -- 'P'
		data, err := os.ReadFile(arg)
		if err != nil {
			return 1
		}
		_, _ = w.Write(data)
		return 0
	case "tail": // tail -c +N -- 'P' | tail -c K -- 'P'
		if len(args) < 5 {
			return 2
		}
		n := strings.TrimPrefix(args[2], "+")
		var num int
		if _, err := fmt.Sscanf(n, "%d", &num); err != nil || num <= 0 {
			return 2
		}
		data, err := os.ReadFile(arg)
		if err != nil {
			return 1
		}
		if strings.HasPrefix(args[2], "+") {
			if num > len(data) {
				num = len(data)
			}
			_, _ = w.Write(data[num-1:])
			return 0
		}
		if num > len(data) {
			num = len(data)
		}
		_, _ = w.Write(data[len(data)-num:])
		return 0
	default:
		return 127
	}
}

// handleDirect 处理 direct-tcpip（跳板转发，ADR-18 建链语义）。
// RFC 4254：channel-specific data = string target address, uint32 target port,
// string originator address, uint32 originator port —— 地址在前。
func (f *fakeSSH) handleDirect(nc ssh.NewChannel) {
	p := nc.ExtraData()
	if len(p) < 4 {
		f.t.Logf("[fake-bastion] direct-tcpip rejected: payload too short (%d)", len(p))
		nc.Reject(ssh.Prohibited, "bad payload")
		return
	}
	al := int(p[0])<<24 | int(p[1])<<16 | int(p[2])<<8 | int(p[3])
	if 4+al > len(p) {
		f.t.Logf("[fake-bastion] direct-tcpip rejected: bad addr length %d (payload %d)", al, len(p))
		nc.Reject(ssh.Prohibited, "bad addr")
		return
	}
	target := string(p[4 : 4+al])
	if 8+al > len(p) {
		f.t.Logf("[fake-bastion] direct-tcpip rejected: missing port (al=%d payload=%d)", al, len(p))
		nc.Reject(ssh.Prohibited, "bad port")
		return
	}
	pl := int(p[4+al])<<24 | int(p[5+al])<<16 | int(p[6+al])<<8 | int(p[7+al])
	full := net.JoinHostPort(target, fmt.Sprint(pl))
	if f.forward != "" && full != f.forward {
		f.t.Logf("[fake-bastion] direct-tcpip rejected: target %q not permitted (allow=%s)", full, f.forward)
		nc.Reject(ssh.Prohibited, "target not permitted")
		return
	}
	f.t.Logf("[fake-bastion] direct-tcpip accepted: %s", full)
	ch, reqs, err := nc.Accept()
	if err != nil {
		f.t.Logf("[fake-bastion] channel accept failed: %v", err)
		return
	}
	defer ch.Close()
	go ssh.DiscardRequests(reqs)
	dconn, err := net.Dial("tcp", full)
	if err != nil {
		f.t.Logf("[fake-bastion] dial %s failed: %v", target, err)
		ch.Close()
		return
	}
	defer dconn.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(ch, dconn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(dconn, ch); done <- struct{}{} }()
	<-done
}

func atoiLast(s string) int {
	var n int
	_, _ = fmt.Sscanf(s, "%d", &n)
	return n
}
