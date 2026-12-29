package tunnel

import (
	"context"
	"testing"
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
