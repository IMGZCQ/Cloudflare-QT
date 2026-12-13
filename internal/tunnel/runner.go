package tunnel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"cfquicktunnel/internal/config"
	"cfquicktunnel/internal/store"
)

// ErrNotRunning 隧道未在运行
var ErrNotRunning = errors.New("隧道未在运行")

// ErrAlreadyRunning 隧道已在运行
var ErrAlreadyRunning = errors.New("隧道已在运行")

// ErrNotPaused 隧道未暂停
var ErrNotPaused = errors.New("隧道未暂停")

// ErrNotPausable 命名隧道不支持暂停
var ErrNotPausable = errors.New("命名隧道不支持暂停，请使用启动/停止")

// ErrUpdating 内核更新中，禁止启动隧道
var ErrUpdating = errors.New("内核更新中，请稍候再试")

// startWaitURL 等待 cloudflared 就绪（临时域名或连接注册成功）的最长时间
const startWaitURL = 30 * time.Second

// startGap 批量启动时相邻两条隧道之间的间隔。
// trycloudflare 的临时隧道创建有频率限制，连续秒开会被判定为滥用并返回 429，故串行启动需留出间隔。
const startGap = 3 * time.Second

// retryDelays 因限流启动失败后的退避重试间隔，依次对应第 1~4 次自动重试
var retryDelays = [...]time.Duration{
	1 * time.Minute,
	3 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

// registeredPattern 匹配命名隧道与 Cloudflare 边缘连接建立的日志（命名隧道没有临时域名输出）
var registeredPattern = regexp.MustCompile(`Registered tunnel connection`)

// configPattern 匹配命名隧道云端下发配置的日志行，捕获其中转义后的 JSON 配置（含 ingress 主机名）
var configPattern = regexp.MustCompile(`Updated to new configuration config="(.*)"`)

// Start 启动单条隧道。除启动本身外还负责限流重试调度：
// 成功时清空重试计数，因 Cloudflare 限流（429/1015）失败时按 retryDelays 排队下一次重试。
func (m *Manager) Start(ctx context.Context, id string) error {
	in := m.getInstance(id)
	// 用户手动启动抢先时，取消排队中的自动重试（重试计数保留，失败后继续按原进度退避）
	if in.cancelPendingRetry() {
		in.appendLog("已取消排队中的自动重试，改为立即启动")
	}
	in.mu.Lock()
	in.rateLimited = false
	in.mu.Unlock()

	err := m.startOnce(ctx, id)
	if err == nil {
		in.clearRetry()
		return nil
	}
	if !m.scheduleRetryIfLimited(id, in, err) {
		// 非限流失败（配置错误、进程缺失等）：清空重试进度，下次限流从 1 分钟重新开始
		in.clearRetry()
	}
	return err
}

// startOnce 执行一次启动：拉起 cloudflared，等待临时域名或连接注册成功
func (m *Manager) startOnce(ctx context.Context, id string) error {
	// 内核更新期间禁止启动隧道，避免旧进程占用可执行文件导致更新下载失败
	if atomic.LoadInt32(&m.updating) == 1 {
		return ErrUpdating
	}
	cfg, ok := m.st.Get(id)
	if !ok {
		return store.ErrNotFound
	}
	if err := m.bin.Ensure(ctx); err != nil {
		return err
	}

	in := m.getInstance(id)
	in.mu.Lock()
	if in.state == StateRunning || in.state == StateStarting || in.state == StatePaused {
		in.mu.Unlock()
		return ErrAlreadyRunning
	}
	in.state = StateStarting
	in.url = ""
	in.lastError = ""
	in.failReason = ""
	in.stopping = false
	in.exitCh = make(chan struct{})
	in.mu.Unlock()

	// 快捷隧道在 cloudflared 与本地服务之间插入本地代理，用于随时暂停/恢复且不丢失域名；
	// 命名隧道（Token 模式）的 ingress 由 Cloudflare 云端下发，本地无法插入代理，故不支持暂停。
	named := cfg.IsNamed()
	baseArgs := []string{"tunnel", "--no-autoupdate", "--protocol", "auto", "--edge-ip-version", cfg.EdgeIPArg(), "--retries", "20"}

	var proxy *localProxy
	var args []string
	if named {
		args = append(baseArgs, "run", "--token", cfg.Token)
	} else {
		proxy = newLocalProxy(cfg.Target())
		proxyAddr, err := proxy.start()
		if err != nil {
			m.markError(in, err)
			return err
		}
		args = append(baseArgs, "--url", proxyAddr)
	}

	cmd := exec.Command(config.CloudflaredPath(), args...)
	hideWindow(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		proxy.stop()
		m.markError(in, err)
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		proxy.stop()
		m.markError(in, err)
		return err
	}
	if err := cmd.Start(); err != nil {
		proxy.stop()
		m.markError(in, err)
		return err
	}

	in.mu.Lock()
	in.cmd = cmd
	in.proxy = proxy
	in.pid = cmd.Process.Pid
	in.startedAt = time.Now().Unix()
	exitCh := in.exitCh
	in.mu.Unlock()
	// 分隔历史日志，便于区分新一轮启动
	in.appendLog("────────── 启动隧道 ──────────")
	if named {
		in.appendLog("启动 cloudflared 命名隧道（Token 模式）")
	} else {
		in.appendLog("启动 cloudflared，目标 " + cfg.Target())
	}

	// 快捷隧道等待临时域名，命名隧道等待连接注册成功；两路都扫描以适配版本差异
	readyCh := make(chan string, 1)
	go scanOutput(stdout, in, readyCh, named)
	go scanOutput(stderr, in, readyCh, named)
	go m.wait(in, cmd, exitCh)

	select {
	case url := <-readyCh:
		in.mu.Lock()
		in.url = url
		if !named && cfg.Paused {
			// 恢复暂停偏好：域名照常分配，访客看到维护页面
			proxy.setPaused(true)
			in.state = StatePaused
		} else {
			in.state = StateRunning
		}
		in.mu.Unlock()
		if url != "" {
			in.appendLog("隧道地址: " + url)
		} else {
			in.appendLog("命名隧道连接已建立")
		}
		return nil
	case <-exitCh:
		// 进程已退出（崩溃/被强杀），wait() 已把真实原因写进 lastError
		in.mu.Lock()
		reason := in.failReason
		if reason == "" {
			reason = in.lastError
		}
		if reason == "" {
			reason = "cloudflared 意外退出"
		}
		in.mu.Unlock()
		return errors.New(reason)
	case <-time.After(startWaitURL):
		// 已识别出具体原因（如限流）时直接用它，而不是笼统的"查看日志"；
		// 若 wait() 已把状态置为 Error 并写入了友好文案，直接复用，避免重复打日志
		in.mu.Lock()
		reason := in.failReason
		alreadyMarked := in.state == StateError && in.lastError != ""
		in.mu.Unlock()
		if reason == "" {
			if named {
				reason = "等待命名隧道连接超时，请检查 Token 是否正确"
			} else {
				reason = "等待隧道地址超时，请查看日志"
			}
		}
		err := errors.New(reason)
		// 只停进程，不动 pending/requeue，避免把排队中的下一轮重启一起取消
		m.stopProcess(id)
		if !alreadyMarked {
			m.markError(in, err)
		}
		return err
	case <-ctx.Done():
		m.stopProcess(id)
		return ctx.Err()
	}
}

// scheduleRetryIfLimited 仅在“因 Cloudflare 限流导致启动失败”时安排退避重试；
// 配置错误、进程缺失等普通失败不重试，避免无意义地反复拉起。返回是否按限流处理。
func (m *Manager) scheduleRetryIfLimited(id string, in *instance, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrUpdating) {
		return false
	}
	in.mu.Lock()
	// 用户停止时 wait() 会把状态置为 Stopped，此时不应再排队重试
	limited := in.rateLimited && in.state == StateError
	in.mu.Unlock()
	if !limited {
		return false
	}
	// 隧道已被删除则放弃重试
	if _, ok := m.st.Get(id); !ok {
		return true
	}
	m.scheduleRetry(id, in)
	return true
}

// scheduleRetry 按 retryDelays 安排下一次自动重试；次数用尽后停止并提示手动启动。
// 重试任务使用独立上下文，用户停止/删除/改配置时通过 cancelPendingRetry 取消。
func (m *Manager) scheduleRetry(id string, in *instance) {
	in.mu.Lock()
	if in.retryCancel != nil {
		// 已有排队中的重试，不重复安排
		in.mu.Unlock()
		return
	}
	if in.retryAttempt >= len(retryDelays) {
		in.retryAttempt = 0
		in.nextRetryAt = 0
		in.mu.Unlock()
		in.appendLog(fmt.Sprintf("自动重试已达上限（%d 次），已停止重试，请稍后手动启动", len(retryDelays)))
		return
	}
	delay := retryDelays[in.retryAttempt]
	in.retryAttempt++
	attempt := in.retryAttempt
	in.nextRetryAt = time.Now().Add(delay).Unix()
	ctx, cancel := context.WithCancel(context.Background())
	in.retryCancel = cancel
	in.retrySeq++
	seq := in.retrySeq
	in.mu.Unlock()

	in.appendLog(fmt.Sprintf("将在 %d 分钟后进行第 %d/%d 次自动重试", int(delay.Minutes()), attempt, len(retryDelays)))

	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return
		}
		in.mu.Lock()
		// 期间被用户停止/删除/改配置（seq 已变）则放弃本轮
		stale := in.retrySeq != seq
		if !stale {
			in.retryCancel = nil
			in.nextRetryAt = 0
		}
		in.mu.Unlock()
		if stale {
			return
		}
		in.appendLog(fmt.Sprintf("开始第 %d/%d 次自动重试", attempt, len(retryDelays)))
		m.startAsync(id)
	}()
}

// retrySnapshot 返回排队中的重试信息；没有排队时返回零值
func (in *instance) retrySnapshot() (attempt, max int, nextRetryAt int64) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.retryCancel == nil {
		return 0, 0, 0
	}
	return in.retryAttempt, len(retryDelays), in.nextRetryAt
}

// cancelPendingRetry 取消尚未触发的自动重试定时器，重试计数保留；返回是否确实取消了排队
func (in *instance) cancelPendingRetry() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.retryCancel == nil {
		return false
	}
	in.retryCancel()
	in.retryCancel = nil
	in.retrySeq++
	in.nextRetryAt = 0
	return true
}

// clearRetry 取消排队中的自动重试并清零计数（启动成功、停止、删除、修改配置时调用）；
// 返回是否确实取消了排队中的重试
func (in *instance) clearRetry() bool {
	cancelled := in.cancelPendingRetry()
	in.mu.Lock()
	in.retryAttempt = 0
	in.mu.Unlock()
	return cancelled
}

// startAsync 在后台重启隧道，调用方立即返回，状态由前端轮询收敛。
// 后台任务运行期间对外统一呈现“启动中”，期间再次触发只会排队一次。
func (m *Manager) startAsync(id string) {
	in := m.getInstance(id)
	in.mu.Lock()
	if in.pending {
		in.requeue = true
		in.mu.Unlock()
		return
	}
	in.pending = true
	in.requeue = false
	ctx := in.newRunCtx()
	in.mu.Unlock()

	go func() {
		for {
			m.stopProcess(id)
			startErr := m.Start(ctx, id)

			in.mu.Lock()
			again := in.requeue
			in.requeue = false
			in.dropRunCtx()
			if again {
				ctx = in.newRunCtx()
			} else {
				in.pending = false
			}
			// Start 内部已记录过的失败（管道错误、等待地址超时）无需重复标记
			needMark := startErr != nil && in.state != StateError &&
				!errors.Is(startErr, context.Canceled) &&
				!errors.Is(startErr, ErrAlreadyRunning) &&
				!errors.Is(startErr, store.ErrNotFound)
			in.mu.Unlock()

			if needMark {
				m.markError(in, startErr)
			}
			if !again {
				return
			}
		}
	}()
}

// newRunCtx 建立可取消的后台启动上下文，调用前需持有 in.mu
func (in *instance) newRunCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	in.cancel = cancel
	return ctx
}

// dropRunCtx 释放后台启动上下文，调用前需持有 in.mu
func (in *instance) dropRunCtx() {
	if in.cancel != nil {
		in.cancel()
		in.cancel = nil
	}
}

// Stop 停止隧道进程，同时取消可能在排队的后台启动任务
func (m *Manager) Stop(id string) error {
	in := m.getInstance(id)
	in.mu.Lock()
	in.queued = false
	in.requeue = false
	in.dropRunCtx()
	in.mu.Unlock()
	if in.clearRetry() {
		in.appendLog("已取消排队中的自动重试")
	}
	return m.stopProcess(id)
}

// stopProcess 结束 cloudflared 子进程
func (m *Manager) stopProcess(id string) error {
	if _, ok := m.st.Get(id); !ok {
		return store.ErrNotFound
	}
	in := m.getInstance(id)

	in.mu.Lock()
	cmd := in.cmd
	if cmd == nil || cmd.Process == nil {
		in.state = StateStopped
		in.url = ""
		in.pid = 0
		in.mu.Unlock()
		return ErrNotRunning
	}
	in.stopping = true
	proc := cmd.Process
	in.mu.Unlock()

	in.appendLog("停止隧道")
	if err := terminate(proc); err != nil {
		proc.Kill()
	}

	// 等 m.wait 回收子进程并清空 in.cmd；超时则强杀。
	// 不要在锁内空转，给 wait goroutine 让出调度机会。
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		in.mu.Lock()
		running := in.cmd != nil
		in.mu.Unlock()
		if !running {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	proc.Kill()
	// 强杀后再等一小段时间确保 wait 完成回收，避免 Windows 上进程对象泄漏
	grace := time.Now().Add(2 * time.Second)
	for time.Now().Before(grace) {
		in.mu.Lock()
		running := in.cmd != nil
		in.mu.Unlock()
		if !running {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// StartAll 启动所有标记了自动启动的隧道。
// 先把待启动的隧道全部标记为"启动中"（queued=true，由 snapshot 转为对外状态），
// 再逐一启动，相邻两条之间间隔 startGap，避免瞬间批量建隧道被 Cloudflare 限流；
// 启动期间用户手动停止/删除会清 queued，循环时跳过。
func (m *Manager) StartAll(ctx context.Context) {
	cfgs := m.st.List()
	for _, cfg := range cfgs {
		if !cfg.AutoStart {
			continue
		}
		in := m.getInstance(cfg.ID)
		in.mu.Lock()
		in.queued = true
		in.mu.Unlock()
	}

	first := true
	for _, cfg := range cfgs {
		if !cfg.AutoStart {
			continue
		}
		in := m.getInstance(cfg.ID)
		// 首条立即启动；其余先等待间隔。等待期间保持 queued=true，界面连续显示"启动中"，不闪"已停止"。
		// 上下文取消（程序退出）时清掉剩余排队标记直接返回，避免卡在"启动中"
		if !first && !waitStartGap(ctx) {
			m.clearQueued(cfgs)
			return
		}
		first = false
		// 真正启动前才清 queued；排队期间被手动停止/删除的隧道 queued 已为 false，直接跳过
		in.mu.Lock()
		queued := in.queued
		in.queued = false
		in.mu.Unlock()
		if !queued {
			continue
		}
		if err := m.Start(ctx, cfg.ID); err != nil {
			in.appendLog("自动启动失败: " + err.Error())
		}
	}
}

// waitStartGap 等待相邻两次启动之间的间隔；上下文取消时返回 false
func waitStartGap(ctx context.Context) bool {
	timer := time.NewTimer(startGap)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// clearQueued 清掉尚未轮到的自动启动排队标记，避免界面一直停留在"启动中"
func (m *Manager) clearQueued(cfgs []store.Tunnel) {
	for _, cfg := range cfgs {
		in := m.getInstance(cfg.ID)
		in.mu.Lock()
		in.queued = false
		in.mu.Unlock()
	}
}

// StopAll 停止全部隧道，用于进程退出前清理
func (m *Manager) StopAll() {
	for _, cfg := range m.st.List() {
		m.Stop(cfg.ID)
	}
}

// wait 回收子进程并更新状态；exitCh 由调用方传入，避免读 in.exitCh 时与新一轮 Start 并发冲突
func (m *Manager) wait(in *instance, cmd *exec.Cmd, exitCh chan struct{}) {
	err := cmd.Wait()

	in.mu.Lock()
	// 若 in.cmd 已被新一轮 Start 替换，说明这是旧进程的回收回调，不要覆盖新状态
	if in.cmd != cmd {
		in.mu.Unlock()
		return
	}
	in.cmd = nil
	in.pid = 0
	in.url = ""
	proxy := in.proxy
	in.proxy = nil
	stopping := in.stopping
	if stopping {
		in.state = StateStopped
		in.lastError = ""
	} else if err != nil {
		in.state = StateError
		if in.failReason != "" {
			// 已从输出识别出具体原因（如限流），直接展示友好文案
			in.lastError = in.failReason
		} else {
			in.lastError = "cloudflared 异常退出: " + err.Error()
		}
	} else {
		in.state = StateStopped
	}
	msg := in.lastError
	in.mu.Unlock()

	// 通知 Start() 的 select：进程已退出，不要傻等超时
	if exitCh != nil {
		close(exitCh)
	}

	if proxy != nil {
		proxy.stop()
	}

	if msg != "" {
		in.appendLog(msg)
	} else {
		in.appendLog("cloudflared 已退出")
	}
}

// markError 标记启动失败
func (m *Manager) markError(in *instance, err error) {
	in.mu.Lock()
	in.state = StateError
	in.lastError = err.Error()
	in.cmd = nil
	in.pid = 0
	in.url = ""
	in.mu.Unlock()
	in.appendLog("错误: " + err.Error())
}

// scanOutput 逐行读取 cloudflared 输出，记录日志并提取隧道就绪信号。
// 快捷隧道就绪信号为临时域名；命名隧道无域名输出，就绪信号为空串（以连接注册成功为准）。
func scanOutput(r io.Reader, in *instance, readyCh chan<- string, named bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		in.appendLog(line)
		if reason := classifyFailure(line); reason != "" {
			in.mu.Lock()
			in.failReason = reason
			// 标记为限流失败，启动结束后据此决定是否退避重试
			in.rateLimited = true
			in.mu.Unlock()
		}
		if url := quickTunnelURL(line); url != "" {
			select {
			case readyCh <- url:
			default:
			}
		} else if named {
			if host := parseHostname(line); host != "" {
				// 云端下发配置里带公网主机名，据此自动获知命名隧道的访问地址
				u := "https://" + host
				in.mu.Lock()
				logURL := false
				if in.state == StateStarting || in.state == StateRunning {
					if in.url != u {
						in.url = u
						// 启动阶段由 Start 统一打印地址，避免重复
						logURL = in.state == StateRunning
					}
				}
				in.mu.Unlock()
				if logURL {
					in.appendLog("隧道地址: " + u)
				}
				select {
				case readyCh <- u:
				default:
				}
			} else if registeredPattern.MatchString(line) {
				select {
				case readyCh <- "":
				default:
				}
			}
		}
	}
	// 新增：检查Scanner读取错误，消除scannererr警告
	if err := sc.Err(); err != nil {
		in.appendLog(fmt.Sprintf("scan output error: %v", err))
	}
}

// ingressConfig 云端下发的 ingress 配置（只关心公网主机名）
type ingressConfig struct {
	Ingress []struct {
		Hostname string `json:"hostname"`
	} `json:"ingress"`
}

// parseHostname 从“Updated to new configuration”日志行中提取第一个公网主机名；无法解析返回空串。
// 日志里的 config 是转义后的 JSON 字符串（形如 config="{\"ingress\":[...]}"），需先反转义再解析。
func parseHostname(line string) string {
	m := configPattern.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	raw, err := strconv.Unquote(`"` + m[1] + `"`)
	if err != nil {
		return ""
	}
	var cfg ingressConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return ""
	}
	for _, rule := range cfg.Ingress {
		if rule.Hostname != "" {
			return rule.Hostname
		}
	}
	return ""
}

// reservedQuickHosts trycloudflare.com 下的固定域名（API/官网等），不是 cloudflared 分配的临时子域
var reservedQuickHosts = map[string]bool{
	"api": true, "www": true, "login": true, "dash": true, "account": true,
	"update": true, "cdn": true, "static": true, "docs": true, "support": true,
	"status": true, "blog": true, "help": true, "developers": true,
}

// errorLinePattern 匹配 cloudflared 错误日志：级别标记、失败文案或 HTTP 报错
var errorLinePattern = regexp.MustCompile(`(?i)\b(ERR|ERRO|ERROR|FATAL|FAILED)\b|http status \d{3}`)

// isErrorOutput 判断该行是否为错误输出。
// 错误行里的地址（如请求失败的 API 端点）不是隧道地址，不能据此判定隧道就绪。
func isErrorOutput(line string) bool {
	return classifyFailure(line) != "" || errorLinePattern.MatchString(line)
}

// quickTunnelURL 从输出行中提取临时隧道地址；错误行或非随机子域返回空串。
// 必须排除错误输出：限流报错形如 Post "https://api.trycloudflare.com/tunnel": HTTP status 429 …
func quickTunnelURL(line string) string {
	if isErrorOutput(line) {
		return ""
	}
	m := urlPattern.FindStringSubmatch(line)
	if m == nil || !isQuickTunnelLabel(m[1]) {
		return ""
	}
	return "https://" + m[1] + ".trycloudflare.com"
}

// isQuickTunnelLabel 判断子域标签是否为 cloudflared 随机分配的隧道名：
// 随机名由多个单词用连字符拼接且较长，固定域名（api、www、update 等）较短且不含连字符
func isQuickTunnelLabel(label string) bool {
	if label == "" || reservedQuickHosts[label] {
		return false
	}
	return strings.Contains(label, "-") || len(label) >= 8
}

// classifyFailure 从 cloudflared 输出中识别明确的失败原因，返回友好提示；无法识别返回空串
func classifyFailure(line string) string {
	lower := strings.ToLower(line)
	// 429 + 1015：trycloudflare 快速隧道限流
	if strings.Contains(line, "429") && strings.Contains(line, "1015") {
		return "因短时间建立隧道过多，已被 Cloudflare 限流（429），请稍后再试"
	}
	if strings.Contains(lower, "provisioning failed") && strings.Contains(line, "429") {
		return "因短时间建立隧道过多，已被 Cloudflare 限流（429），请稍后再试"
	}
	return ""
}
