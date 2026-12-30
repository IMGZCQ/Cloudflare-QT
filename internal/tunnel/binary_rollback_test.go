package tunnel

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cfquicktunnel/internal/logbuf"
	"cfquicktunnel/internal/store"
)

func writeFakeKernel(t *testing.T, path, marker string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create fake kernel: %v", err)
	}
	if _, err := f.WriteString(marker); err != nil {
		t.Fatalf("write fake kernel: %v", err)
	}
	if err := f.Truncate(minBinarySize); err != nil {
		t.Fatalf("truncate fake kernel: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close fake kernel: %v", err)
	}
}

func withFakeProbe(t *testing.T, fn func(path string) string) {
	t.Helper()
	old := probeBinaryVersion
	probeBinaryVersion = fn
	t.Cleanup(func() { probeBinaryVersion = old })
}

func TestInstallBinaryFileBacksUpAndRollsBack(t *testing.T) {
	withFakeProbe(t, func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		switch {
		case strings.HasPrefix(string(data), "old"):
			return "cloudflared version 2026.11.0"
		case strings.HasPrefix(string(data), "new"):
			return "cloudflared version 2026.12.0"
		default:
			return ""
		}
	})
	dir := t.TempDir()
	dst := filepath.Join(dir, "cloudflared")
	writeFakeKernel(t, dst, "old-kernel")
	writeFakeKernel(t, dst+".download", "new-kernel")

	ver, err := installBinaryFile(dst)
	if err != nil {
		t.Fatalf("installBinaryFile: %v", err)
	}
	if !strings.Contains(ver, "2026.12.0") {
		t.Fatalf("unexpected version %q", ver)
	}
	data, err := os.ReadFile(dst)
	if err != nil || !strings.HasPrefix(string(data), "new") {
		t.Fatalf("dst should contain new kernel, err=%v", err)
	}
	data, err = os.ReadFile(dst + binaryBackupSuffix)
	if err != nil || !strings.HasPrefix(string(data), "old") {
		t.Fatalf("backup should contain old kernel, err=%v", err)
	}

	ver, err = rollbackBinaryFile(dst)
	if err != nil {
		t.Fatalf("rollbackBinaryFile: %v", err)
	}
	if !strings.Contains(ver, "2026.11.0") {
		t.Fatalf("unexpected rollback version %q", ver)
	}
	data, err = os.ReadFile(dst)
	if err != nil || !strings.HasPrefix(string(data), "old") {
		t.Fatalf("dst should be restored to old kernel, err=%v", err)
	}
	if _, err := os.Stat(dst + binaryBackupSuffix); !os.IsNotExist(err) {
		t.Fatalf("backup should be consumed after rollback, err=%v", err)
	}
}

func TestInstallBinaryFileAutoRestoresOldWhenNewInvalid(t *testing.T) {
	withFakeProbe(t, func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		if strings.HasPrefix(string(data), "old") {
			return "old-version"
		}
		return "" // 新内核校验失败
	})
	dir := t.TempDir()
	dst := filepath.Join(dir, "cloudflared")
	writeFakeKernel(t, dst, "old-kernel")
	writeFakeKernel(t, dst+".download", "new-broken")

	if _, err := installBinaryFile(dst); err == nil || !strings.Contains(err.Error(), "已自动恢复旧内核") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || !strings.HasPrefix(string(data), "old") {
		t.Fatalf("old kernel should be restored, err=%v", err)
	}
	if _, err := os.Stat(dst + ".download"); !os.IsNotExist(err) {
		t.Fatalf("broken download should be removed, err=%v", err)
	}
}

func TestInstallBinaryFileFirstInstallInvalidLeavesNoBinary(t *testing.T) {
	withFakeProbe(t, func(string) string { return "" })
	dir := t.TempDir()
	dst := filepath.Join(dir, "cloudflared")
	writeFakeKernel(t, dst+".download", "new-broken")

	if _, err := installBinaryFile(dst); err == nil {
		t.Fatal("expected error for invalid first install")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("invalid binary should not remain installed, err=%v", err)
	}
}

type fakeUpdateBinary struct {
	latest            string
	version           string
	verifyDownloadErr error
	installErr        error
	verifyErr         error
	rollbackErr       error
	installCalls      atomic.Int32
	rollbackCalls     atomic.Int32
	ensureCalls       atomic.Int32
}

func (f *fakeUpdateBinary) Ensure(context.Context) error         { f.ensureCalls.Add(1); return nil }
func (f *fakeUpdateBinary) Download(context.Context) error       { return nil }
func (f *fakeUpdateBinary) DownloadToTemp(context.Context) error { return nil }
func (f *fakeUpdateBinary) Install() error {
	f.installCalls.Add(1)
	return f.installErr
}
func (f *fakeUpdateBinary) Rollback() error {
	f.rollbackCalls.Add(1)
	return f.rollbackErr
}
func (f *fakeUpdateBinary) VerifyDownload() error { return f.verifyDownloadErr }
func (f *fakeUpdateBinary) Verify() error         { return f.verifyErr }
func (f *fakeUpdateBinary) Status() BinaryStatus {
	return BinaryStatus{Path: "fake", Ready: true, Version: f.version}
}
func (f *fakeUpdateBinary) LatestVersion(context.Context) (string, error) { return f.latest, nil }
func (f *fakeUpdateBinary) onReady(func())                                {}

// failingStartProvider 模拟新内核无法执行：启动立即返回错误
type failingStartProvider struct {
	done chan struct{}
}

func newFailingStartProvider() *failingStartProvider {
	p := &failingStartProvider{done: make(chan struct{})}
	close(p.done)
	return p
}
func (f *failingStartProvider) Start(context.Context) (string, error) {
	return "", errors.New("exec format error")
}
func (f *failingStartProvider) Stop()                 {}
func (f *failingStartProvider) PID() int              { return 0 }
func (f *failingStartProvider) Done() <-chan struct{} { return f.done }
func (f *failingStartProvider) Err() error            { return errors.New("exec format error") }

func setupUpdateTestManager(t *testing.T, fake *fakeUpdateBinary) (*Manager, store.Tunnel) {
	t.Helper()
	t.Setenv("CFQT_DATA_DIR", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg, err := st.Add(store.Tunnel{
		Type:   store.TypeQuick,
		Scheme: "http",
		Host:   "127.0.0.1",
		Port:   8080,
		Name:   "更新测试",
	})
	if err != nil {
		t.Fatalf("add tunnel: %v", err)
	}
	m := &Manager{
		st:            st,
		bin:           fake,
		inst:          make(map[string]*instance),
		newProviderFn: func(store.Tunnel, string, *instance) provider { return newFailingStartProvider() },
	}
	return m, cfg
}

func attachRunningInstance(m *Manager, id string) (*instance, *stoppableLinkProvider) {
	prov := newStoppableLinkProvider()
	in := &instance{
		state:  StateRunning,
		url:    "https://example.trycloudflare.com",
		prov:   prov,
		exitCh: make(chan struct{}),
		logs:   logbuf.New(maxLogLines),
	}
	m.mu.Lock()
	m.inst[id] = in
	m.mu.Unlock()
	go m.wait(in, prov, in.exitCh)
	return in, prov
}

func TestUpdateBinaryRollsBackWhenNewKernelFailsToStart(t *testing.T) {
	fake := &fakeUpdateBinary{
		latest:    "2026.12.0",
		version:   "cloudflared version 2026.11.0 (built 2026-11-01)",
		verifyErr: errors.New("cloudflared 可执行文件无法运行"),
	}
	m, cfg := setupUpdateTestManager(t, fake)
	old := updateVerifyWait
	oldPoll := updateVerifyPoll
	updateVerifyWait = 200 * time.Millisecond
	updateVerifyPoll = 10 * time.Millisecond
	t.Cleanup(func() {
		updateVerifyWait = old
		updateVerifyPoll = oldPoll
	})
	in, _ := attachRunningInstance(m, cfg.ID)
	defer func() {
		_ = m.Stop(cfg.ID)
		for i := 0; i < 50; i++ {
			in.mu.Lock()
			pending := in.pending
			in.mu.Unlock()
			if !pending {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = m.Stop(cfg.ID)
	}()

	updated, err := m.UpdateBinary(context.Background())
	if updated {
		t.Fatal("update should report failure when verifying new kernel fails")
	}
	if err == nil || !strings.Contains(err.Error(), "已自动回滚旧内核") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	if fake.installCalls.Load() != 1 {
		t.Fatalf("expected 1 install call, got %d", fake.installCalls.Load())
	}
	if fake.rollbackCalls.Load() != 1 {
		t.Fatalf("expected 1 rollback call, got %d", fake.rollbackCalls.Load())
	}
}

func TestUpdateBinaryStopsBeforeChangingBinaryWhenDownloadInvalid(t *testing.T) {
	fake := &fakeUpdateBinary{
		latest:            "2026.12.0",
		version:           "cloudflared version 2026.11.0",
		verifyDownloadErr: errors.New("待安装内核体积异常"),
	}
	m, cfg := setupUpdateTestManager(t, fake)
	in, _ := attachRunningInstance(m, cfg.ID)
	defer m.Stop(cfg.ID)

	updated, err := m.UpdateBinary(context.Background())
	if updated || err == nil {
		t.Fatalf("expected preflight failure, got updated=%v err=%v", updated, err)
	}
	if fake.installCalls.Load() != 0 || fake.rollbackCalls.Load() != 0 {
		t.Fatalf("install/rollback must not run when download validation fails")
	}
	if state, _, _, _, _ := in.snapshot(); state != StateRunning {
		t.Fatalf("running tunnel should stay untouched, got %q", state)
	}
}

func TestWaitUpdatedBinaryDoesNotRollbackOnNetworkFailureWhenBinaryRuns(t *testing.T) {
	fake := &fakeUpdateBinary{verifyErr: nil}
	m, cfg := setupUpdateTestManager(t, fake)
	in := &instance{state: StateError, logs: logbuf.New(maxLogLines)}
	m.mu.Lock()
	m.inst[cfg.ID] = in
	m.mu.Unlock()

	if err := m.waitUpdatedBinary(context.Background(), map[string]bool{cfg.ID: true}); err != nil {
		t.Fatalf("binary runs normally, network error should not trigger rollback: %v", err)
	}
}
