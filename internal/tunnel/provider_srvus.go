package tunnel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// srvusAddr srv.us 的 SSH 入口。实测 443 为 HTTPS 端口，不接受 SSH 连接
	srvusAddr = "srv.us:22"
	// srvusUser 使用 nomatch 跳过 GitHub/GitLab 用户名校验，避免额外的账户查询
	srvusUser = "nomatch"
	// srvusPingInterval 连接保活间隔，用于尽快发现静默断线
	srvusPingInterval = 20 * time.Second
	// srvusReconnectMin / srvusReconnectMax 断线重连的退避区间
	srvusReconnectMin = 3 * time.Second
	srvusReconnectMax = 60 * time.Second
)

// srvusConnectTimeout 单次连接（含拨号、握手与读取地址）超时；测试时可缩短
var srvusConnectTimeout = 25 * time.Second

// srvusURLPattern 匹配 srv.us 在 session 通道输出的公网地址
var srvusURLPattern = regexp.MustCompile(`https://[a-z2-7]+\.srv\.us/?`)

// srvusServerAddr 实际拨号地址，测试时可替换为本机监听地址模拟握手阻塞
var srvusServerAddr = srvusAddr

// srvusProvider 通过内置 SSH 客户端把本地代理端口反向转发到 srv.us。
// srv.us 的域名由 SSH 公钥与 -R 序号派生，因此启动、重连都必须使用持久化的序号。
type srvusProvider struct {
	deps providerDeps

	// stopCtx 在 Stop 时取消，用于中断拨号、握手、读取地址与重连退避
	stopCtx    context.Context
	stopCancel context.CancelFunc
	done       chan struct{}
	doneOnce   sync.Once

	mu   sync.Mutex
	conn *srvusConn
	err  error
}

func newSrvusProvider(deps providerDeps) provider {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	return &srvusProvider{
		deps:       deps,
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
		done:       make(chan struct{}),
	}
}

// connectContext 返回同时响应启动上下文与停止信号的连接上下文
func (p *srvusProvider) connectContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(p.stopCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// Start 建立 SSH 隧道并等待公网地址；失败时返回错误，成功后由后台协程负责断线重连
func (p *srvusProvider) Start(ctx context.Context) (string, error) {
	cfg := p.deps.cfg
	if cfg.SrvusIndex <= 0 {
		return "", errors.New("SRV.US 隧道缺少序号")
	}
	p.deps.logf("启动 SRV.US 隧道（SSH 远程转发），目标 " + cfg.OriginTarget())

	connCtx, cancel := p.connectContext(ctx)
	defer cancel()
	conn, url, err := p.connect(connCtx)
	if err != nil {
		p.finish(err)
		return "", err
	}
	if err := connCtx.Err(); err != nil {
		conn.close()
		p.finish(err)
		return "", err
	}
	// 连接建立后到登记前可能已被停止，此时不再启动维护协程或回填地址
	if !p.setConn(conn) {
		conn.close()
		p.finish(context.Canceled)
		return "", context.Canceled
	}
	p.deps.logf("SRV.US 隧道序号 #" + strconv.Itoa(cfg.SrvusIndex) + "，公网地址由密钥与序号固定")
	go p.maintain(conn)
	return url, nil
}

func (p *srvusProvider) Stop() {
	p.stopCancel()
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()
	if conn != nil {
		conn.close()
	}
}

func (p *srvusProvider) PID() int { return 0 }

func (p *srvusProvider) Done() <-chan struct{} { return p.done }

func (p *srvusProvider) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *srvusProvider) stopped() bool {
	return p.stopCtx.Err() != nil
}

// setConn 登记当前连接；provider 已停止时返回 false，调用方负责关闭连接
func (p *srvusProvider) setConn(c *srvusConn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped() {
		return false
	}
	p.conn = c
	return true
}

func (p *srvusProvider) finish(err error) {
	p.mu.Lock()
	if p.err == nil && err != nil {
		p.err = err
	}
	p.mu.Unlock()
	p.doneOnce.Do(func() { close(p.done) })
}

// connect 建立一次 SSH 连接、打开 session 并请求远程转发，最后从 session 输出解析地址。
// 注意：不能省略 session，srv.us 只通过 session 通道回传地址（ssh -N 拿不到地址）。
func (p *srvusProvider) connect(ctx context.Context) (*srvusConn, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	cfg := p.deps.cfg
	signer, hostKeyCB, err := srvusSSHConfigFiles()
	if err != nil {
		return nil, "", err
	}
	clientCfg := &ssh.ClientConfig{
		User:            srvusUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: hostKeyCB,
		Timeout:         srvusConnectTimeout,
		ClientVersion:   "SSH-2.0-cfquicktunnel",
	}

	dialer := net.Dialer{Timeout: srvusConnectTimeout}
	start := time.Now()
	raw, err := dialer.DialContext(ctx, "tcp", srvusServerAddr)
	if err != nil {
		return nil, "", fmt.Errorf("连接 %s 失败: %w", srvusServerAddr, err)
	}
	// 拨号、握手、打开 session、请求转发与读取地址共用同一个总超时，
	// 避免对端只接受 TCP 却不响应时永远卡在“启动中”
	_ = raw.SetDeadline(start.Add(srvusConnectTimeout))
	// SSH 握手、打开 session、转发请求与读取地址都不接收 ctx，这里在取消时让连接立即到期，
	// 打断阻塞中的读写；连接建立后清除 deadline，避免影响后续长连接。
	handshakeDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			_ = raw.SetDeadline(time.Now())
		case <-handshakeDone:
		}
	}()
	var stopWatchOnce sync.Once
	stopWatch := func() {
		stopWatchOnce.Do(func() {
			close(handshakeDone)
			<-watchDone
		})
	}
	defer stopWatch()

	// 取消或停止导致失败时统一返回 ctx 错误，便于调用方区分主动停止与真实故障
	fail := func(err error) (*srvusConn, string, error) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", ctxErr
		}
		return nil, "", err
	}

	conn, chans, reqs, err := ssh.NewClientConn(raw, srvusAddr, clientCfg)
	if err != nil {
		_ = raw.Close()
		return fail(fmt.Errorf("SSH 握手失败: %w", err))
	}
	client := ssh.NewClient(conn, chans, reqs)

	sess, err := client.NewSession()
	if err != nil {
		_ = client.Close()
		return fail(fmt.Errorf("打开 SSH session 失败: %w", err))
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = client.Close()
		return fail(err)
	}

	// srv.us 的 forwarded-tcpip 里 OriginAddr 是域名而非 IP，x/crypto 自带的远程转发会拒绝该通道，
	// 因此这里自行注册通道处理器，收到通道后直接连本地代理端口。
	forwards := client.HandleChannelOpen("forwarded-tcpip")

	req := struct {
		Addr string
		Port uint32
	}{"127.0.0.1", uint32(cfg.SrvusIndex)}
	ok, _, err := client.SendRequest("tcpip-forward", true, ssh.Marshal(&req))
	if err != nil {
		_ = client.Close()
		return fail(fmt.Errorf("请求远程转发失败: %w", err))
	}
	if !ok {
		_ = client.Close()
		return fail(errors.New("srv.us 拒绝了远程转发请求"))
	}

	c := &srvusConn{
		client:    client,
		session:   sess,
		reader:    bufio.NewReader(stdout),
		localAddr: dialAddr(p.deps.localAddr),
		logf:      p.deps.logf,
	}
	url, err := c.waitURL(ctx)
	if err != nil {
		c.close()
		return fail(err)
	}
	stopWatch()
	// 握手阶段可能为响应取消设置过 deadline，连接就绪后清除，恢复长连接
	_ = raw.SetDeadline(time.Time{})
	if err := ctx.Err(); err != nil {
		c.close()
		return nil, "", err
	}
	c.forwards = forwards
	go c.serveChannels()
	return c, url, nil
}

// maintain 监控连接，断开后按退避策略自动重连；序号不变时公网地址保持不变
func (p *srvusProvider) maintain(conn *srvusConn) {
	backoff := srvusReconnectMin
	for {
		waitErr := p.watch(conn)
		conn.close()
		if p.stopped() {
			p.finish(nil)
			return
		}
		p.deps.logf("SRV.US 连接已断开: " + errText(waitErr))
		if p.deps.linkDown != nil {
			p.deps.linkDown("连接已断开（" + errText(waitErr) + "），正在自动重连")
		}

		for {
			delay := backoff
			select {
			case <-p.stopCtx.Done():
				p.finish(nil)
				return
			case <-time.After(delay):
			}
			if p.stopped() {
				p.finish(nil)
				return
			}
			next, url, err := p.connect(p.stopCtx)
			if err != nil {
				if p.stopped() {
					p.finish(nil)
					return
				}
				backoff *= 2
				if backoff > srvusReconnectMax {
					backoff = srvusReconnectMax
				}
				p.deps.logf(fmt.Sprintf("SRV.US 重连失败: %v（%s 后重试）", err, backoff))
				if p.deps.linkDown != nil {
					p.deps.linkDown("重连失败：" + err.Error())
				}
				continue
			}
			// 重连期间可能已被停止，登记失败或已停止时不再回填地址
			if !p.setConn(next) {
				next.close()
				p.finish(nil)
				return
			}
			if p.stopped() {
				next.close()
				p.finish(nil)
				return
			}
			p.deps.logf("SRV.US 重连成功: " + url)
			p.deps.setURL(url)
			if p.deps.linkUp != nil {
				p.deps.linkUp()
			}
			conn = next
			backoff = srvusReconnectMin
			break
		}
	}
}

// watch 阻塞到连接断开或收到停止信号
func (p *srvusProvider) watch(c *srvusConn) error {
	readErr := make(chan error, 1)
	go func() { readErr <- c.readLoop() }()
	ticker := time.NewTicker(srvusPingInterval)
	defer ticker.Stop()
	for {
		select {
		case err := <-readErr:
			if err == nil {
				err = errors.New("连接已关闭")
			}
			return err
		case <-p.stopCtx.Done():
			return nil
		case <-ticker.C:
			if err := c.ping(10 * time.Second); err != nil {
				return fmt.Errorf("保活失败: %w", err)
			}
		}
	}
}

// srvusConn 一次 SSH 隧道连接
type srvusConn struct {
	client    *ssh.Client
	session   *ssh.Session
	reader    *bufio.Reader
	forwards  <-chan ssh.NewChannel
	localAddr string
	logf      func(string)

	closeOnce sync.Once
}

func (c *srvusConn) close() {
	c.closeOnce.Do(func() {
		_ = c.session.Close()
		_ = c.client.Close()
	})
}

// waitURL 读取 srv.us 回传的地址行（形如 "1: https://xxx.srv.us/"）
func (c *srvusConn) waitURL(ctx context.Context) (string, error) {
	type result struct {
		url string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		for {
			line, err := c.reader.ReadString('\n')
			line = strings.TrimSpace(line)
			if line != "" {
				c.logf(line)
			}
			if m := srvusURLPattern.FindString(line); m != "" {
				ch <- result{url: strings.TrimSuffix(m, "/")}
				return
			}
			if err != nil {
				ch <- result{err: fmt.Errorf("读取 srv.us 地址失败: %w", err)}
				return
			}
		}
	}()
	select {
	case r := <-ch:
		return r.url, r.err
	case <-time.After(srvusConnectTimeout):
		return "", errors.New("等待 srv.us 分配地址超时")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// readLoop 持续读取 session 输出，连接断开时返回错误
func (c *srvusConn) readLoop() error {
	for {
		line, err := c.reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if line != "" {
			c.logf(line)
		}
		if err != nil {
			return err
		}
	}
}

// ping 发送保活请求，用于发现半开连接
func (c *srvusConn) ping(timeout time.Duration) error {
	done := make(chan error, 1)
	go func() {
		_, _, err := c.client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		// 主动断开，确保阻塞中的 SendRequest 一并退出
		c.close()
		return errors.New("keepalive 超时")
	}
}

// serveChannels 处理 srv.us 打开的 forwarded-tcpip 通道
func (c *srvusConn) serveChannels() {
	for nc := range c.forwards {
		ch, reqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go ssh.DiscardRequests(reqs)
		go c.forward(ch)
	}
}

// forward 把 SSH 通道转发到本地代理端口，暂停/恢复由代理层负责
func (c *srvusConn) forward(ch ssh.Channel) {
	defer ch.Close()
	conn, err := net.DialTimeout("tcp", c.localAddr, 10*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(conn, ch)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(ch, conn)
		done <- struct{}{}
	}()
	<-done
	_ = ch.CloseWrite()
}

// dialAddr 把本地代理地址（含 http:// 前缀）转成 net.Dial 需要的 host:port
func dialAddr(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// errText 提取错误文案，便于日志展示
func errText(err error) string {
	if err == nil {
		return "连接已关闭"
	}
	if errors.Is(err, io.EOF) {
		return "连接已关闭"
	}
	return err.Error()
}
