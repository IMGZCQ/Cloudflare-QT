package tunnel

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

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

// ErrSrvusResetting 正在重置 SRV.US 域名（轮换 SSH 密钥），禁止启动隧道
var ErrSrvusResetting = errors.New("正在重置 SRV.US 域名，请稍候再试")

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

// Start 启动单条隧道。除启动本身外还负责限流重试调度：
// 成功时清空重试计数，因 Cloudflare 限流（429/1015）失败时按 retryDelays 排队下一次重试。
func (m *Manager) Start(ctx context.Context, id string) error {
	in := m.getInstance(id)
	// 用户手动启动抢先时，取消排队中的自动重试（重试计数保留，失败后继续按原进度退避）
	if in.cancelPendingRetry() {
		in.appendLog("已取消排队中的自动重试，改为立即启动")
	}

	err := m.startOnce(ctx, id)
	if err == nil {
		in.clearRetry()
		return nil
	}
	if !m.scheduleRetryIfLimited(id, in, err) {
		// 非限流失败（配置错误、连接失败等）：清空重试进度，下次限流从 1 分钟重新开始
		in.clearRetry()
	}
	return err
}

// startOnce 执行一次启动：按隧道类型选择 provider，等待公网地址就绪
func (m *Manager) startOnce(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// 内核更新期间禁止启动隧道，避免旧进程占用可执行文件导致更新失败
	if atomic.LoadInt32(&m.updating) == 1 {
		return ErrUpdating
	}
	// 重置 SRV.US 域名（轮换 SSH 密钥）期间禁止启动，避免新连接仍使用旧密钥
	if atomic.LoadInt32(&m.resetSrv) == 1 {
		return ErrSrvusResetting
	}
	cfg, ok := m.st.Get(id)
	if !ok {
		return store.ErrNotFound
	}
	// SRV.US 隧道使用内置 SSH 客户端，不依赖 cloudflared
	if !cfg.IsSrvus() {
		if err := m.bin.Ensure(ctx); err != nil {
			return err
		}
	}

	in := m.getInstance(id)
	in.mu.Lock()
	if err := ctx.Err(); err != nil {
		in.mu.Unlock()
		return err
	}
	if in.state == StateRunning || in.state == StateStarting || in.state == StatePaused || in.state == StateReconnecting {
		in.mu.Unlock()
		return ErrAlreadyRunning
	}
	in.state = StateStarting
	in.url = ""
	in.lastError = ""
	in.pausedBeforeDrop = false
	in.stopping = false
	in.exitCh = make(chan struct{})
	in.mu.Unlock()

	// 快捷隧道与 SRV.US 隧道在隧道与本地服务之间插入本地代理，用于随时暂停/恢复且不丢失地址；
	// 命名隧道（Token 模式）的 ingress 由云端下发，本地无法插入代理，故不支持暂停。
	var proxy *localProxy
	localAddr := ""
	if !cfg.IsNamed() {
		// 申请隧道时先剥离路径：只把协议、地址与端口交给本地代理，路径在拿到公网地址后再拼接
		proxy = newLocalProxy(cfg.OriginTarget())
		addr, err := proxy.start()
		if err != nil {
			m.markError(in, err)
			return err
		}
		localAddr = addr
	}

	in.mu.Lock()
	in.proxy = proxy
	in.mu.Unlock()

	// 分隔历史日志，便于区分新一轮启动
	in.appendLog("────────── 启动隧道 ──────────")

	prov, url, err := m.startWithFallback(ctx, in, cfg, localAddr)
	if err != nil {
		proxy.stop()
		if prov != nil {
			prov.Stop()
		}
		in.mu.Lock()
		if in.prov == prov {
			in.prov = nil
		}
		if in.proxy == proxy {
			in.proxy = nil
		}
		stopping := in.stopping
		in.pid = 0
		if stopping {
			// 启动过程中用户已点击停止，不回显错误
			in.state = StateStopped
			in.lastError = ""
		}
		in.mu.Unlock()
		if !stopping {
			m.markError(in, err)
		}
		return err
	}

	publicURL := cfg.PublicURL(url)
	in.mu.Lock()
	in.prov = prov
	in.url = publicURL
	in.pid = prov.PID()
	in.state = StateRunning
	if proxy != nil && cfg.Paused {
		// 恢复暂停偏好：地址照常分配，访客看到维护页面
		proxy.setPaused(true)
		in.state = StatePaused
	}
	exitCh := in.exitCh
	in.mu.Unlock()

	if publicURL != "" {
		in.appendLog("隧道地址: " + publicURL)
	} else if cfg.IsNamed() {
		in.appendLog("命名隧道连接已建立")
	}

	go m.wait(in, prov, exitCh)
	return nil
}

// startWithFallback 启动当前隧道接入。快捷隧道因 Cloudflare 限流（429/1015）失败时，
// 立即在同一隧道上改用稳定域名的 SRV.US 接入，不让用户等待退避重试；
// SRV.US 也起不来时仍按限流错误返回，交给原有退避重试在下一轮先试快捷隧道、再切换。
// 返回最终 provider（可能已创建但启动失败）、公网地址，以及错误。
func (m *Manager) startWithFallback(ctx context.Context, in *instance, cfg store.Tunnel, localAddr string) (provider, string, error) {
	prov := m.newProvider(cfg, localAddr, in)
	in.mu.Lock()
	in.prov = prov
	in.mu.Unlock()

	url, err := prov.Start(ctx)
	if err == nil || !cfg.IsQuick() {
		return prov, url, err
	}
	var limited *rateLimitError
	if !errors.As(err, &limited) {
		return prov, "", err
	}

	prov.Stop()
	in.appendLog("快捷隧道被 Cloudflare 限流，立即切换 SRV.US 隧道")

	saved, ierr := m.st.EnsureSrvusIndex(cfg.ID)
	if ierr != nil {
		in.appendLog("SRV.US 序号分配失败: " + ierr.Error())
		return prov, "", &rateLimitError{msg: limited.msg + "；自动切换 SRV.US 失败: " + ierr.Error()}
	}
	next := m.newSrvusProvider(saved, localAddr, in)
	in.mu.Lock()
	in.prov = next
	in.mu.Unlock()

	nextURL, serr := next.Start(ctx)
	if serr != nil {
		next.Stop()
		in.appendLog("SRV.US 隧道启动失败: " + serr.Error())
		return next, "", &rateLimitError{msg: limited.msg + "；自动切换 SRV.US 隧道失败: " + serr.Error()}
	}
	return next, nextURL, nil
}

// scheduleRetryIfLimited 仅在“因 Cloudflare 限流导致启动失败”时安排退避重试；
// 配置错误、连接失败等普通失败不重试，避免无意义地反复拉起。返回是否按限流处理。
func (m *Manager) scheduleRetryIfLimited(id string, in *instance, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrUpdating) {
		return false
	}
	var limited *rateLimitError
	if !errors.As(err, &limited) {
		return false
	}
	// 用户已停止（状态被置为 stopped）时不再排队重试
	in.mu.Lock()
	state := in.state
	in.mu.Unlock()
	if state != StateError {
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

// StartAsync 校验启动条件后在后台启动隧道并立即返回。
// 启动期间的中间态与失败原因由轮询收敛，界面可立即响应停止操作。
func (m *Manager) StartAsync(id string) error {
	if _, ok := m.st.Get(id); !ok {
		return store.ErrNotFound
	}
	if atomic.LoadInt32(&m.updating) == 1 {
		return ErrUpdating
	}
	if atomic.LoadInt32(&m.resetSrv) == 1 {
		return ErrSrvusResetting
	}
	in := m.getInstance(id)
	in.mu.Lock()
	state := in.state
	pending := in.pending
	in.mu.Unlock()
	if pending || state == StateRunning || state == StateStarting || state == StatePaused || state == StateReconnecting {
		return ErrAlreadyRunning
	}
	m.startAsync(id)
	return nil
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
			m.stopProcessWith(id, false)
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

// Stop 停止隧道进程/连接，同时取消可能在排队的后台启动任务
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

// stopProcess 结束隧道（cloudflared 子进程或 SSH 连接）
func (m *Manager) stopProcess(id string) error {
	return m.stopProcessWith(id, true)
}

// stopProcessWith 结束隧道；waitPending 为 true 时若后台启动尚未产出 provider，
// 会等待启动协程响应取消后再返回（供用户停止/重置使用）；后台重启前清理旧进程时传 false。
func (m *Manager) stopProcessWith(id string, waitPending bool) error {
	if _, ok := m.st.Get(id); !ok {
		return store.ErrNotFound
	}
	in := m.getInstance(id)

	in.mu.Lock()
	prov := in.prov
	if prov == nil && (!in.pending || !waitPending) {
		in.state = StateStopped
		in.url = ""
		in.pid = 0
		in.stopping = false
		in.mu.Unlock()
		return ErrNotRunning
	}
	in.stopping = true
	in.mu.Unlock()

	in.appendLog("停止隧道")
	if prov == nil {
		// 后台启动尚未产出 provider：上下文已取消，等待启动协程收尾
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			in.mu.Lock()
			prov = in.prov
			pending := in.pending
			if prov == nil && !pending {
				in.state = StateStopped
				in.url = ""
				in.pid = 0
				in.lastError = ""
				in.stopping = false
				in.mu.Unlock()
				return nil
			}
			in.mu.Unlock()
			if prov != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if prov == nil {
			in.mu.Lock()
			in.state = StateStopped
			in.url = ""
			in.pid = 0
			in.lastError = ""
			in.stopping = false
			in.mu.Unlock()
			return nil
		}
	}
	prov.Stop()

	// 等 provider 的 wait 回调清空 in.prov；超时则再次强制停止。
	// 不要在锁内空转，给后台协程让出调度机会。
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		in.mu.Lock()
		running := in.prov != nil
		in.mu.Unlock()
		if !running {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	prov.Stop()
	// 再等一小段时间确保资源回收，避免进程/连接对象泄漏
	grace := time.Now().Add(2 * time.Second)
	for time.Now().Before(grace) {
		in.mu.Lock()
		running := in.prov != nil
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

// ResetSrvusDomains 重置所有 SRV.US 隧道的公网域名：
// 先生成并校验新密钥（失败时不触碰现有连接），再停止正在使用 SRV.US 的隧道
// （含暂停、启动中及限流自动切换中的），原子替换共用的 SSH 密钥后重启已停止的隧道以获取新域名。
// 未能停止的隧道不计入重启数量，通过 failed 返回。隧道配置与序号保留。
func (m *Manager) ResetSrvusDomains() (restarted int, failed int, err error) {
	if !atomic.CompareAndSwapInt32(&m.resetSrv, 0, 1) {
		return 0, 0, ErrSrvusResetting
	}

	stage, err := srvusStageKey()
	if err != nil {
		atomic.StoreInt32(&m.resetSrv, 0)
		return 0, 0, err
	}

	var ids []string
	for _, cfg := range m.st.List() {
		in := m.getInstance(cfg.ID)
		state, _, _, _, _ := in.snapshot()
		active := state == StateRunning || state == StatePaused || state == StateStarting || state == StateReconnecting
		if !active {
			continue
		}
		// 只处理正在实际使用 SRV.US 的隧道：SRV.US 类型、当前由 SRV.US 接入承载（含快捷隧道限流自动切换），
		// 以及正启动中且已分配过序号的（可能即将切换到 SRV.US）
		if cfg.IsSrvus() || in.usesSrvusProvider() || (state == StateStarting && cfg.SrvusIndex > 0) {
			ids = append(ids, cfg.ID)
		}
	}

	var stopped []string
	for _, id := range ids {
		if serr := m.stopForSrvusReset(id); serr != nil {
			if errors.Is(serr, store.ErrNotFound) {
				continue
			}
			failed++
			m.getInstance(id).appendLog("重置 SRV.US 域名时隧道未能停止，未切换新域名: " + serr.Error())
			continue
		}
		stopped = append(stopped, id)
	}

	if commitErr := srvusCommitKey(stage); commitErr != nil {
		// 密钥替换失败时旧密钥仍在原位，先把已停止的隧道用原密钥恢复运行
		atomic.StoreInt32(&m.resetSrv, 0)
		for _, id := range stopped {
			m.getInstance(id).appendLog("SRV.US 密钥替换失败，使用原密钥恢复隧道")
			m.startAsync(id)
		}
		return 0, failed, fmt.Errorf("%w（已使用原密钥恢复 %d 条隧道）", commitErr, len(stopped))
	}

	atomic.StoreInt32(&m.resetSrv, 0)
	for _, id := range stopped {
		m.getInstance(id).appendLog("SRV.US 域名密钥已重置，正在重启以获取新域名")
		m.startAsync(id)
	}
	return len(stopped), failed, nil
}

// stopForSrvusReset 停止隧道并确认其 provider 已释放，用于重置域名时区分真实停止与超时残留
func (m *Manager) stopForSrvusReset(id string) error {
	if err := m.Stop(id); err != nil && !errors.Is(err, ErrNotRunning) {
		return err
	}
	in := m.getInstance(id)
	in.mu.Lock()
	stillRunning := in.prov != nil
	in.mu.Unlock()
	if stillRunning {
		return errors.New("隧道停止超时")
	}
	return nil
}

// wait 等待 provider 结束并更新状态；exitCh 由调用方传入，避免读 in.exitCh 时与新一轮 Start 并发冲突
func (m *Manager) wait(in *instance, prov provider, exitCh chan struct{}) {
	<-prov.Done()
	err := prov.Err()

	in.mu.Lock()
	// 若 in.prov 已被新一轮 Start 替换，说明这是旧 provider 的回收回调，不要覆盖新状态
	if in.prov != prov {
		in.mu.Unlock()
		return
	}
	in.prov = nil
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
		in.lastError = err.Error()
	} else {
		in.state = StateStopped
	}
	msg := in.lastError
	in.mu.Unlock()

	// 通知 Start() 的 select：隧道已结束，不要傻等超时
	if exitCh != nil {
		close(exitCh)
	}

	if proxy != nil {
		proxy.stop()
	}

	if msg != "" {
		in.appendLog(msg)
	} else {
		in.appendLog("隧道已停止")
	}
}

// markError 标记启动失败
func (m *Manager) markError(in *instance, err error) {
	in.mu.Lock()
	in.state = StateError
	in.lastError = err.Error()
	in.prov = nil
	in.pid = 0
	in.url = ""
	in.mu.Unlock()
	in.appendLog("错误: " + err.Error())
}
