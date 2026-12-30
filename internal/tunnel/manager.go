package tunnel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"cfquicktunnel/internal/favicon"
	"cfquicktunnel/internal/logbuf"
	"cfquicktunnel/internal/store"
)

// State 隧道运行状态
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StatePaused   State = "paused"
	// StateReconnecting 连接已断开、后台正在自动重连（SRV.US）；公网地址保留但当前不可用
	StateReconnecting State = "reconnecting"
	StateError        State = "error"
)

// maxLogLines 每条隧道保留的最大日志行数
const maxLogLines = 200

// Item 前端展示用的隧道视图（配置 + 运行态）
type Item struct {
	store.Tunnel
	State        State  `json:"state"`
	URL          string `json:"url"`
	PID          int    `json:"pid"`
	StartedAt    int64  `json:"startedAt"`
	LastError    string `json:"lastError"`
	RetryAttempt int    `json:"retryAttempt"` // 当前限流退避重试的序号，0 表示没有排队重试
	RetryMax     int    `json:"retryMax"`     // 限流退避重试总次数
	NextRetryAt  int64  `json:"nextRetryAt"`  // 下次自动重试的时间（Unix 秒），0 表示未排队
	FaviconMtime int64  `json:"faviconMtime"` // favicon 文件修改时间，0 表示未缓存；前端用它做版本号破缓存
}

// instance 单条隧道的运行态
type instance struct {
	mu        sync.Mutex
	state     State
	url       string
	pid       int
	startedAt int64
	lastError string
	logs      *logbuf.RingWriter
	prov      provider // 当前隧道接入方式（cloudflared 子进程或 srv.us SSH 连接）
	proxy     *localProxy
	stopping  bool
	queued    bool               // 已排入自动启动队列，尚未轮到
	pending   bool               // 后台启动任务进行中
	requeue   bool               // 后台启动期间配置又变了，需再跑一轮
	cancel    context.CancelFunc // 取消后台启动任务
	exitCh    chan struct{}      // wait() 通知 Start() 进程已退出；每轮 Start 重建

	// pausedBeforeDrop 断线重连前是否处于暂停状态，重连成功后据此恢复“已暂停”
	pausedBeforeDrop bool

	retryAttempt int                // 已安排的限流退避重试次数
	nextRetryAt  int64              // 下次自动重试的时间（Unix 秒），0 表示无
	retryCancel  context.CancelFunc // 取消排队中的重试
	retrySeq     int                // 重试定时器代号，用于识别已失效的定时器
}

// usesSrvusProvider 当前是否由 SRV.US 接入承载（用于重置域名时识别限流自动切换的快捷隧道）
func (in *instance) usesSrvusProvider() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	_, ok := in.prov.(*srvusProvider)
	return ok
}

// appendLog 追加一行日志；时间前缀在写入前拼好，环形缓冲内只存纯文本。
// RingWriter 内部自带锁，这里不需要再持 in.mu。
func (in *instance) appendLog(line string) {
	in.logs.Write([]byte(time.Now().Format("15:04:05") + " " + line + "\n"))
}

func (in *instance) snapshot() (State, string, int, int64, string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.pending || in.queued {
		// 后台重启或排队等待中：统一对外显示“启动中”，避免旧地址与中间态闪现
		return StateStarting, "", in.pid, in.startedAt, ""
	}
	return in.state, in.url, in.pid, in.startedAt, in.lastError
}

// binaryService 抽象 cloudflared 内核生命周期，便于测试更新与回滚流程
type binaryService interface {
	Ensure(context.Context) error
	Download(context.Context) error
	DownloadToTemp(context.Context) error
	Install() error
	Rollback() error
	VerifyDownload() error
	Verify() error
	Status() BinaryStatus
	LatestVersion(context.Context) (string, error)
	onReady(func())
}

// 更新后等待重启隧道离开“启动中”的时间；超时但内核可执行时不回滚，避免误判慢网络
var (
	updateVerifyWait = 8 * time.Second
	updateVerifyPoll = 100 * time.Millisecond
)

// Manager 组合配置仓库与 cloudflared 进程管理
type Manager struct {
	st  *store.Store
	bin binaryService
	fav *favicon.Cache

	mu       sync.Mutex
	inst     map[string]*instance
	updating int32 // atomic bool，内核更新期间为 1，阻止新的 Start 调用
	resetSrv int32 // atomic bool，SRV.US 域名重置（轮换 SSH 密钥）期间为 1，阻止新的 Start 调用

	// newProviderFn 仅测试使用：替换真实的 cloudflared / SRV.US provider 构造
	newProviderFn func(cfg store.Tunnel, localAddr string, in *instance) provider
}

// NewManager 创建管理器
func NewManager(st *store.Store) *Manager {
	m := &Manager{st: st, bin: &binary{}, inst: make(map[string]*instance)}
	// favicon 缓存加载失败不影响主流程
	if fc, err := favicon.New(); err == nil {
		m.fav = fc
		// 启动时为存量隧道补抓 favicon（内部按 hash 去重，已有缓存的不会重复请求）
		for _, cfg := range st.List() {
			m.ensureFavicon(cfg)
		}
	}
	// 注册下载完成回调：自动重试因等待二进制而进入 error 状态的隧道
	m.bin.onReady(m.retryErrorTunnels)
	return m
}

// retryErrorTunnels 下载完成后，自动重试所有 error 状态的隧道（SRV.US 隧道不依赖 cloudflared，不参与）
func (m *Manager) retryErrorTunnels() {
	for _, cfg := range m.st.List() {
		if cfg.IsSrvus() {
			continue
		}
		in := m.getInstance(cfg.ID)
		in.mu.Lock()
		shouldRetry := in.state == StateError
		in.mu.Unlock()
		if shouldRetry {
			in.appendLog("cloudflared 下载完成，自动重试启动")
			m.startAsync(cfg.ID)
		}
	}
}

// BinaryStatus 返回 cloudflared 状态
func (m *Manager) BinaryStatus() BinaryStatus { return m.bin.Status() }

// DownloadBinary 手动触发下载
func (m *Manager) DownloadBinary(ctx context.Context) error { return m.bin.Download(ctx) }

// LatestVersion 返回 GitHub 上 cloudflared 的最新版本号
func (m *Manager) LatestVersion(ctx context.Context) (string, error) { return m.bin.LatestVersion(ctx) }

// UpdateBinary 更新 cloudflared 内核：先把最新版本下载到临时文件（期间隧道保持运行），
// 下载并校验新内核可执行后再停止全部隧道、替换可执行文件，最后重启所有更新前正在运行的隧道。
// 若安装失败或重启后校验发现新内核无法运行，自动回滚旧内核并恢复隧道。
// 返回是否实际执行了更新（已是最新时 updated=false）。
func (m *Manager) UpdateBinary(ctx context.Context) (updated bool, err error) {
	latest, err := m.bin.LatestVersion(ctx)
	if err != nil {
		return false, err
	}
	current := parseVersionNumber(m.bin.Status().Version)
	if current != "" && current == latest {
		return false, nil
	}

	// 先下载到临时文件：隧道保持运行，下载失败也不影响现有连接；
	// 期间允许正常启动隧道（运行快照在下载完成后才采集，新启动的隧道也会被重启恢复）
	if err := m.bin.DownloadToTemp(ctx); err != nil {
		return false, err
	}
	// 安装前校验新文件可执行，避免损坏文件导致停掉隧道后又装不上
	if err := m.bin.VerifyDownload(); err != nil {
		return false, err
	}

	// 进入停止-替换窗口，禁止新的 Start
	if !atomic.CompareAndSwapInt32(&m.updating, 0, 1) {
		return false, errors.New("内核更新已在进行中")
	}

	// 记录更新前正在运行的 cloudflared 隧道，更新后自动恢复（不限于 autoStart）。
	// SRV.US 隧道不依赖 cloudflared，更新内核时不停止也不重启。
	running := m.collectRunningCloudflared()
	m.stopCloudflaredTunnels()

	// 替换可执行文件后解除启动限制
	installErr := m.bin.Install()
	atomic.StoreInt32(&m.updating, 0)

	// 无论替换成功与否都重启更新前正在运行的隧道（Install 内部已在失败时恢复旧内核）。
	m.restartTunnels(running)
	if installErr != nil {
		return false, installErr
	}

	// 重启后健康检查：若新内核无法运行则回滚旧内核并恢复隧道
	if verifyErr := m.waitUpdatedBinary(ctx, running); verifyErr != nil {
		if !atomic.CompareAndSwapInt32(&m.updating, 0, 1) {
			return false, errors.New("内核更新已在进行中")
		}
		// 回滚前先停掉残留的 cloudflared 进程，释放文件占用（Windows 无法覆盖运行中的可执行文件）
		m.stopCloudflaredTunnels()
		rollbackErr := m.bin.Rollback()
		atomic.StoreInt32(&m.updating, 0)
		m.restartTunnels(running)
		if rollbackErr != nil {
			return false, fmt.Errorf("新内核启动校验失败（%v），且回滚旧内核失败: %w", verifyErr, rollbackErr)
		}
		return false, fmt.Errorf("新内核启动校验失败，已自动回滚旧内核: %w", verifyErr)
	}
	return true, nil
}

// collectRunningCloudflared 收集当前处于活动状态的 cloudflared 隧道 ID
func (m *Manager) collectRunningCloudflared() map[string]bool {
	running := make(map[string]bool)
	for _, item := range m.List() {
		if item.IsSrvus() {
			continue
		}
		switch item.State {
		case StateRunning, StateStarting, StatePaused, StateReconnecting:
			running[item.ID] = true
		}
	}
	return running
}

// stopCloudflaredTunnels 停止全部 cloudflared 隧道，SRV.US 隧道不受影响
func (m *Manager) stopCloudflaredTunnels() {
	for _, cfg := range m.st.List() {
		if cfg.IsSrvus() {
			continue
		}
		m.Stop(cfg.ID)
	}
}

// restartTunnels 后台重新启动指定隧道；失败原因由对应隧道状态和日志记录
func (m *Manager) restartTunnels(running map[string]bool) {
	for _, cfg := range m.st.List() {
		if cfg.IsSrvus() || !running[cfg.ID] {
			continue
		}
		m.startAsync(cfg.ID)
	}
}

// waitUpdatedBinary 等待被重启的隧道离开启动中，并确认新内核仍可执行。
// 隧道失败但内核可执行时视为网络/配置问题，不误判回滚；等待超时但内核正常也不回滚。
func (m *Manager) waitUpdatedBinary(ctx context.Context, running map[string]bool) error {
	if len(running) == 0 {
		return m.bin.Verify()
	}
	deadline := time.Now().Add(updateVerifyWait)
	for {
		allSettled := true
		hasError := false
		for id := range running {
			cfg, ok := m.st.Get(id)
			if !ok {
				continue
			}
			switch m.itemOf(cfg).State {
			case StateStarting:
				allSettled = false
			case StateError:
				hasError = true
			}
		}
		if hasError {
			return m.bin.Verify()
		}
		if allSettled || !time.Now().Before(deadline) {
			return m.bin.Verify()
		}
		select {
		case <-ctx.Done():
			// 请求取消不代表内核异常；已安装完成，按当前内核可执行性判断
			return m.bin.Verify()
		case <-time.After(updateVerifyPoll):
		}
	}
}

// newProvider 按隧道类型选择接入方式
func (m *Manager) newProvider(cfg store.Tunnel, localAddr string, in *instance) provider {
	if m.newProviderFn != nil {
		return m.newProviderFn(cfg, localAddr, in)
	}
	if cfg.IsSrvus() {
		return m.newSrvusProvider(cfg, localAddr, in)
	}
	var prov provider
	prov = newCloudflaredProvider(providerDeps{
		cfg:       cfg,
		localAddr: localAddr,
		logf:      in.appendLog,
		setURL:    func(u string) { m.setInstanceURL(in, prov, u, cfg) },
	})
	return prov
}

// newSrvusProvider 构造 SRV.US（内置 SSH 远程转发）接入，供显式 SRV.US 隧道与限流自动切换共用
func (m *Manager) newSrvusProvider(cfg store.Tunnel, localAddr string, in *instance) provider {
	var prov provider
	prov = newSrvusProvider(providerDeps{
		cfg:       cfg,
		localAddr: localAddr,
		logf:      in.appendLog,
		setURL:    func(u string) { m.setInstanceURL(in, prov, u, cfg) },
		linkDown:  func(reason string) { m.setLinkDown(in, prov, reason) },
		linkUp:    func() { m.setLinkUp(in, prov) },
	})
	return prov
}

// setLinkDown 隧道连接断开或重连失败：从“运行中/已暂停”切到“重连中”，保留公网地址并记录原因，
// 不再让界面把已断开的连接显示为正常运行。仅当 prov 仍是当前 provider 时生效。
func (m *Manager) setLinkDown(in *instance, prov provider, reason string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.prov != prov {
		return
	}
	switch in.state {
	case StateRunning, StatePaused:
		in.pausedBeforeDrop = in.state == StatePaused
		in.state = StateReconnecting
		in.lastError = reason
	case StateReconnecting:
		in.lastError = reason
	}
}

// setLinkUp 重连成功：恢复断线前的运行状态并清除重连提示。仅当 prov 仍是当前 provider 时生效。
func (m *Manager) setLinkUp(in *instance, prov provider) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.prov != prov || in.state != StateReconnecting {
		return
	}
	if in.pausedBeforeDrop {
		in.state = StatePaused
	} else {
		in.state = StateRunning
	}
	in.pausedBeforeDrop = false
	in.lastError = ""
}

// setInstanceURL 运行中更新公网地址（命名隧道云端下发 / SRV.US 重连后回填），并按配置拼接路径。
// 仅当 prov 仍是该隧道当前 provider 时生效，避免旧 provider 的延迟回调污染新一轮运行态。
func (m *Manager) setInstanceURL(in *instance, prov provider, u string, cfg store.Tunnel) {
	u = cfg.PublicURL(u)
	in.mu.Lock()
	if in.prov != prov {
		in.mu.Unlock()
		return
	}
	changed := in.url != u && (in.state == StateStarting || in.state == StateRunning || in.state == StateReconnecting)
	in.url = u
	running := in.state == StateRunning || in.state == StateReconnecting
	in.mu.Unlock()
	if changed && running {
		in.appendLog("隧道地址: " + u)
	}
}

// getInstance 获取（或创建）运行态记录
func (m *Manager) getInstance(id string) *instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	in, ok := m.inst[id]
	if !ok {
		in = &instance{state: StateStopped, logs: logbuf.New(maxLogLines)}
		m.inst[id] = in
	}
	return in
}

// List 返回全部隧道视图
func (m *Manager) List() []Item {
	cfgs := m.st.List()
	items := make([]Item, 0, len(cfgs))
	for _, cfg := range cfgs {
		items = append(items, m.itemOf(cfg))
	}
	return items
}

func (m *Manager) itemOf(cfg store.Tunnel) Item {
	in := m.getInstance(cfg.ID)
	state, url, pid, startedAt, lastErr := in.snapshot()
	retryAttempt, retryMax, nextRetryAt := in.retrySnapshot()
	_, favMtime := m.FaviconInfo(cfg.ID)
	// 不向接口调用方暴露命名隧道 Token 明文
	if cfg.Token != "" {
		cfg.Token = store.TokenMask
	}
	return Item{
		Tunnel:       cfg,
		State:        state,
		URL:          url,
		PID:          pid,
		StartedAt:    startedAt,
		LastError:    lastErr,
		RetryAttempt: retryAttempt,
		RetryMax:     retryMax,
		NextRetryAt:  nextRetryAt,
		FaviconMtime: favMtime,
	}
}

// Get 返回单条隧道视图
func (m *Manager) Get(id string) (Item, error) {
	cfg, ok := m.st.Get(id)
	if !ok {
		return Item{}, store.ErrNotFound
	}
	return m.itemOf(cfg), nil
}

// Create 新增隧道配置，autoStart 为真时在后台启动
func (m *Manager) Create(cfg store.Tunnel) (Item, error) {
	saved, err := m.st.Add(cfg)
	if err != nil {
		return Item{}, err
	}
	m.ensureFavicon(saved)
	item := m.itemOf(saved)
	if saved.AutoStart {
		m.startAsync(saved.ID)
		item.State = StateStarting
	}
	return item, nil
}

// Update 修改隧道配置。仅当本地目标变化时才重启运行中的隧道，改名、自动启动等改动不打断连接。
// 重启放到后台进行，接口立即返回“启动中”，前端不必等待临时地址。
// Paused 字段不由前端表单提交，这里总是继承旧值，避免编辑名称时把暂停状态悄悄清掉。
func (m *Manager) Update(id string, cfg store.Tunnel) (Item, error) {
	old, ok := m.st.Get(id)
	if !ok {
		return Item{}, store.ErrNotFound
	}
	// 继承持久化的暂停偏好，防止编辑其他字段时被覆盖
	cfg.Paused = old.Paused
	// 序号与公网域名绑定，编辑时永不改变
	cfg.SrvusIndex = old.SrvusIndex
	// 命名隧道与自身连接方式强绑定，禁止互转；快捷隧道与 SRV.US 隧道允许互转
	if old.IsNamed() || cfg.IsNamed() {
		cfg.Type = old.Type
	}
	// 列表接口不下发 Token 明文：编辑命名隧道时留空或回传脱敏占位，均沿用已保存的 Token
	if old.IsNamed() && (cfg.Token == "" || cfg.Token == store.TokenMask) {
		cfg.Token = old.Token
	}
	if err := cfg.Normalize(); err != nil {
		return Item{}, err
	}

	// 目标、边缘 IP 版本、Token 或隧道类型变化时，运行中/启动中/已暂停都需要重启（暂停偏好在重启后由 Start 恢复）
	state, _, _, _, _ := m.getInstance(id).snapshot()
	live := state == StateRunning || state == StateStarting || state == StatePaused || state == StateReconnecting
	restart := live && (cfg.Target() != old.Target() || cfg.EdgeIPArg() != old.EdgeIPArg() || cfg.Token != old.Token || cfg.Type != old.Type)

	// 先落库：配置校验或写入失败时不会连带停掉正在运行的隧道
	saved, err := m.st.Update(id, cfg)
	if err != nil {
		return Item{}, err
	}

	// 配置已变更，取消排队中的限流自动重试（若需要重启，会由下面的 startAsync 重新排定）
	in := m.getInstance(id)
	if in.clearRetry() {
		in.appendLog("配置已修改，已取消排队中的自动重试")
	}

	// 目标地址变化时重新抓取 favicon（ensureFavicon 内部做 hash 去重）
	if cfg.Target() != old.Target() {
		m.ensureFavicon(saved)
	}

	item := m.itemOf(saved)
	if restart {
		m.startAsync(saved.ID)
		item.State = StateStarting
		item.URL = ""
		item.LastError = ""
	}
	return item, nil
}

// Delete 停止并删除隧道
func (m *Manager) Delete(id string) error {
	if err := m.Stop(id); err != nil && !errors.Is(err, ErrNotRunning) {
		return err
	}
	if err := m.st.Delete(id); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.inst, id)
	m.mu.Unlock()
	return nil
}

// Logs 返回隧道日志。from 为客户端上次拿到的 total，传 0 表示全量。
// 返回增量行与当前 total；当 from 早于已被丢弃的行时返回当前全部保留行，客户端据此重对齐。
func (m *Manager) Logs(id string, from uint64) ([]string, uint64, error) {
	if _, ok := m.st.Get(id); !ok {
		return nil, 0, store.ErrNotFound
	}
	lines, total := m.getInstance(id).logs.LinesFrom(from)
	return lines, total, nil
}

// ensureFavicon 在后台抓取该隧道的 favicon；目标地址未变化时自动跳过
func (m *Manager) ensureFavicon(cfg store.Tunnel) {
	// 命名隧道没有本地目标地址，无法抓取 favicon
	if m.fav == nil || cfg.IsNamed() {
		return
	}
	m.fav.Ensure(cfg.ID, cfg.Target())
}

// FaviconInfo 返回隧道已缓存的 favicon 文件路径与修改时间；没有则返回空串和 0
func (m *Manager) FaviconInfo(id string) (string, int64) {
	if m.fav == nil {
		return "", 0
	}
	return m.fav.FileInfo(id)
}

// Pause 暂停隧道：cloudflared 进程保持运行，本地代理切换为维护页面。
func (m *Manager) Pause(id string) error {
	cfg, ok := m.st.Get(id)
	if !ok {
		return store.ErrNotFound
	}
	// 命名隧道 ingress 由云端下发，本地无代理层，无法切换到维护页
	if !cfg.CanPause() {
		return ErrNotPausable
	}
	in := m.getInstance(id)
	in.mu.Lock()
	if in.state != StateRunning {
		in.mu.Unlock()
		return ErrNotRunning
	}
	// 先落库，再切内存状态：避免落库失败后 UI 显示已暂停但重启后丢失
	if err := m.persistPaused(id, true); err != nil {
		in.mu.Unlock()
		return err
	}
	if in.proxy != nil {
		in.proxy.setPaused(true)
	}
	in.state = StatePaused
	in.mu.Unlock()
	in.appendLog("隧道已暂停，本地服务断开")
	return nil
}

// persistPaused 把暂停偏好写入配置，供程序重启后恢复暂停状态
func (m *Manager) persistPaused(id string, paused bool) error {
	cfg, ok := m.st.Get(id)
	if !ok || cfg.Paused == paused {
		return nil
	}
	cfg.Paused = paused
	_, err := m.st.Update(id, cfg)
	return err
}

// Resume 恢复隧道：本地代理恢复转发到真实服务。
func (m *Manager) Resume(id string) error {
	cfg, ok := m.st.Get(id)
	if !ok {
		return store.ErrNotFound
	}
	// 命名隧道不支持暂停，也就无所谓恢复
	if !cfg.CanPause() {
		return ErrNotPausable
	}
	in := m.getInstance(id)
	in.mu.Lock()
	if in.state != StatePaused {
		in.mu.Unlock()
		return ErrNotPaused
	}
	if err := m.persistPaused(id, false); err != nil {
		in.mu.Unlock()
		return err
	}
	if in.proxy != nil {
		in.proxy.setPaused(false)
	}
	in.state = StateRunning
	in.mu.Unlock()
	in.appendLog("隧道已恢复，本地服务已连接")
	return nil
}
