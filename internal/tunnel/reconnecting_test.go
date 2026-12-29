package tunnel

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cfquicktunnel/internal/logbuf"
	"cfquicktunnel/internal/store"
)

// fakeLinkProvider 仅用于测试 manager 的连接健康状态回调，不建立真实连接
type fakeLinkProvider struct{ done chan struct{} }

func (f *fakeLinkProvider) Start(context.Context) (string, error) { return "", nil }
func (f *fakeLinkProvider) Stop()                                 {}
func (f *fakeLinkProvider) PID() int                              { return 0 }
func (f *fakeLinkProvider) Done() <-chan struct{}                 { return f.done }
func (f *fakeLinkProvider) Err() error                            { return nil }

// newLinkedInstance 构造一条处于运行态的实例，并挂上给定的 provider
func newLinkedInstance(state State, url string, prov provider) *instance {
	in := &instance{state: state, url: url, prov: prov, exitCh: make(chan struct{})}
	return in
}

func TestLinkDownMarksReconnectingAndLinkUpRestoresRunning(t *testing.T) {
	m := &Manager{}
	prov := &fakeLinkProvider{}
	in := newLinkedInstance(StateRunning, "https://abc.srv.us", prov)

	m.setLinkDown(in, prov, "连接已断开（连接已关闭），正在自动重连")
	state, url, _, _, lastErr := in.snapshot()
	if state != StateReconnecting {
		t.Fatalf("expected state %q after link down, got %q", StateReconnecting, state)
	}
	if url != "https://abc.srv.us" {
		t.Fatalf("expected url kept during reconnect, got %q", url)
	}
	if lastErr == "" {
		t.Fatal("expected non-empty lastError after link down")
	}

	// 重连失败只更新原因，仍保持“重连中”
	m.setLinkDown(in, prov, "重连失败：dial tcp: i/o timeout")
	_, _, _, _, lastErr = in.snapshot()
	if lastErr != "重连失败：dial tcp: i/o timeout" {
		t.Fatalf("expected updated lastError, got %q", lastErr)
	}

	m.setLinkUp(in, prov)
	state, url, _, _, lastErr = in.snapshot()
	if state != StateRunning {
		t.Fatalf("expected state %q after link up, got %q", StateRunning, state)
	}
	if url != "https://abc.srv.us" {
		t.Fatalf("expected url after link up, got %q", url)
	}
	if lastErr != "" {
		t.Fatalf("expected empty lastError after link up, got %q", lastErr)
	}
}

func TestLinkUpRestoresPausedState(t *testing.T) {
	m := &Manager{}
	prov := &fakeLinkProvider{}
	in := newLinkedInstance(StatePaused, "https://abc.srv.us", prov)

	m.setLinkDown(in, prov, "连接已断开")
	if state, _, _, _, _ := in.snapshot(); state != StateReconnecting {
		t.Fatalf("expected reconnecting, got %q", state)
	}
	m.setLinkUp(in, prov)
	if state, _, _, _, _ := in.snapshot(); state != StatePaused {
		t.Fatalf("expected paused restored after link up, got %q", state)
	}
}

func TestLinkCallbacksIgnoreStaleProvider(t *testing.T) {
	m := &Manager{}
	oldProv := &fakeLinkProvider{}
	newProv := &fakeLinkProvider{}
	in := newLinkedInstance(StateRunning, "https://new.srv.us", newProv)

	m.setLinkDown(in, oldProv, "旧连接断开")
	if state, _, _, _, lastErr := in.snapshot(); state != StateRunning || lastErr != "" {
		t.Fatalf("stale provider must not change state, got state=%q lastError=%q", state, lastErr)
	}
	m.setLinkDown(in, newProv, "连接已断开")
	m.setLinkUp(in, oldProv)
	if state, _, _, _, _ := in.snapshot(); state != StateReconnecting {
		t.Fatalf("stale provider must not clear reconnecting, got %q", state)
	}
}

// stoppableLinkProvider 可控制结束的测试 provider，用于验证停止/删除时的资源回收
type stoppableLinkProvider struct {
	done  chan struct{}
	once  sync.Once
	stops atomic.Int32
}

func newStoppableLinkProvider() *stoppableLinkProvider {
	return &stoppableLinkProvider{done: make(chan struct{})}
}

func (f *stoppableLinkProvider) Start(context.Context) (string, error) { return "", nil }
func (f *stoppableLinkProvider) Stop() {
	f.stops.Add(1)
	f.once.Do(func() { close(f.done) })
}
func (f *stoppableLinkProvider) PID() int              { return 0 }
func (f *stoppableLinkProvider) Done() <-chan struct{} { return f.done }
func (f *stoppableLinkProvider) Err() error            { return nil }

func newReconnectingManager(t *testing.T) (*Manager, store.Tunnel) {
	t.Helper()
	t.Setenv("CFQT_DATA_DIR", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg, err := st.Add(store.Tunnel{
		Type:   store.TypeSrvus,
		Scheme: "http",
		Host:   "127.0.0.1",
		Port:   8080,
		Name:   "重连测试",
	})
	if err != nil {
		t.Fatalf("add tunnel: %v", err)
	}
	return &Manager{st: st, inst: make(map[string]*instance)}, cfg
}

// attachReconnectingInstance 挂入一个已断线、正在等待重连的实例并启动 wait 协程
func attachReconnectingInstance(m *Manager, id string, prov *stoppableLinkProvider) (*instance, chan struct{}) {
	in := &instance{
		state:  StateRunning,
		url:    "https://abc.srv.us",
		prov:   prov,
		exitCh: make(chan struct{}),
		logs:   logbuf.New(maxLogLines),
	}
	m.mu.Lock()
	m.inst[id] = in
	m.mu.Unlock()
	go m.wait(in, prov, in.exitCh)
	m.setLinkDown(in, prov, "连接已断开（连接已关闭），正在自动重连")
	return in, in.exitCh
}

func TestStopWhileReconnectingReleasesProviderAndIgnoresStaleCallbacks(t *testing.T) {
	m, cfg := newReconnectingManager(t)
	prov := newStoppableLinkProvider()
	in, exitCh := attachReconnectingInstance(m, cfg.ID, prov)

	if state, _, _, _, _ := in.snapshot(); state != StateReconnecting {
		t.Fatalf("expected reconnecting before stop, got %q", state)
	}
	if err := m.Stop(cfg.ID); err != nil {
		t.Fatalf("Stop during reconnect: %v", err)
	}
	state, url, pid, _, lastErr := in.snapshot()
	if state != StateStopped || url != "" || pid != 0 || lastErr != "" {
		t.Fatalf("unexpected state after stop: state=%q url=%q pid=%d lastErr=%q", state, url, pid, lastErr)
	}
	in.mu.Lock()
	provLeft, proxyLeft := in.prov, in.proxy
	in.mu.Unlock()
	if provLeft != nil || proxyLeft != nil {
		t.Fatalf("resources not released after stop: prov=%v proxy=%v", provLeft, proxyLeft)
	}
	select {
	case <-exitCh:
	default:
		t.Fatal("wait goroutine should finish after provider stopped")
	}
	// 停止后旧 provider 的延迟回调不得把状态改回重连中或运行中
	m.setLinkUp(in, prov)
	m.setLinkDown(in, prov, "旧回调")
	if state, _, _, _, lastErr := in.snapshot(); state != StateStopped || lastErr != "" {
		t.Fatalf("stale callback changed state after stop: state=%q lastErr=%q", state, lastErr)
	}
}

func TestDeleteWhileReconnectingReleasesProviderAndRemovesInstance(t *testing.T) {
	m, cfg := newReconnectingManager(t)
	prov := newStoppableLinkProvider()
	in, exitCh := attachReconnectingInstance(m, cfg.ID, prov)

	if err := m.Delete(cfg.ID); err != nil {
		t.Fatalf("Delete during reconnect: %v", err)
	}
	if _, ok := m.st.Get(cfg.ID); ok {
		t.Fatal("tunnel config should be removed")
	}
	m.mu.Lock()
	_, exists := m.inst[cfg.ID]
	m.mu.Unlock()
	if exists {
		t.Fatal("instance should be removed from manager")
	}
	select {
	case <-exitCh:
	default:
		t.Fatal("wait goroutine should finish after delete")
	}
	// 删除后旧 provider 回调不应引发异常
	m.setLinkUp(in, prov)
	m.setLinkDown(in, prov, "旧回调")
	if state, _, _, _, _ := in.snapshot(); state != StateStopped {
		t.Fatalf("expected stopped after delete, got %q", state)
	}
}

func TestUpdateNameWhileReconnectingKeepsConnection(t *testing.T) {
	m, cfg := newReconnectingManager(t)
	prov := newStoppableLinkProvider()
	in, exitCh := attachReconnectingInstance(m, cfg.ID, prov)

	updated, err := m.Update(cfg.ID, store.Tunnel{
		Type:   cfg.Type,
		Name:   "新名称",
		Scheme: cfg.Scheme,
		Host:   cfg.Host,
		Port:   cfg.Port,
	})
	if err != nil {
		t.Fatalf("Update during reconnect: %v", err)
	}
	if updated.Name != "新名称" {
		t.Fatalf("name not updated, got %q", updated.Name)
	}
	if updated.State != StateReconnecting || updated.URL != "https://abc.srv.us" || updated.LastError == "" {
		t.Fatalf("rename must keep reconnecting state: state=%q url=%q lastErr=%q", updated.State, updated.URL, updated.LastError)
	}
	if prov.stops.Load() != 0 {
		t.Fatal("rename must not stop the reconnecting provider")
	}
	if state, _, _, _, _ := in.snapshot(); state != StateReconnecting {
		t.Fatalf("instance should stay reconnecting after rename, got %q", state)
	}
	// 收尾：释放测试协程
	prov.Stop()
	select {
	case <-exitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("wait goroutine did not finish during cleanup")
	}
}
