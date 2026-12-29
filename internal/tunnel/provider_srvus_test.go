package tunnel

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"cfquicktunnel/internal/store"
)

// startBlockedHandshake 启动一个只接受 TCP 连接、不回传 SSH banner 的假服务端，
// 用于把 SRV.US 的 SSH 握手稳定阻塞在网络读取阶段。
func startBlockedHandshake(t *testing.T) (accepted <-chan net.Conn, addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ch := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		ch <- conn
	}()
	return ch, ln.Addr().String()
}

func newTestSrvusProvider(t *testing.T) *srvusProvider {
	t.Helper()
	t.Setenv("CFQT_DATA_DIR", t.TempDir())
	p := newSrvusProvider(providerDeps{
		cfg: store.Tunnel{
			Type:       store.TypeSrvus,
			Scheme:     "http",
			Host:       "127.0.0.1",
			Port:       8080,
			SrvusIndex: 1,
		},
		localAddr: "127.0.0.1:1",
		logf:      func(string) {},
		setURL:    func(string) {},
	})
	srv, ok := p.(*srvusProvider)
	if !ok {
		t.Fatalf("unexpected provider type %T", p)
	}
	return srv
}

func waitAccepted(t *testing.T, ch <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn := <-ch:
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not connect to fake server")
		return nil
	}
}

func waitProviderResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("provider Start did not return promptly after cancellation")
		return nil
	}
}

// TestSrvusStartTimesOutStalledHandshake 服务端只接受 TCP 却不回 SSH banner 时，
// 启动应在连接超时后返回错误并结束 provider，而不是一直卡在“启动中”。
func TestSrvusStartTimesOutStalledHandshake(t *testing.T) {
	accepted, addr := startBlockedHandshake(t)
	oldAddr := srvusServerAddr
	srvusServerAddr = addr
	t.Cleanup(func() { srvusServerAddr = oldAddr })
	oldTimeout := srvusConnectTimeout
	srvusConnectTimeout = 300 * time.Millisecond
	t.Cleanup(func() { srvusConnectTimeout = oldTimeout })

	p := newTestSrvusProvider(t)
	start := time.Now()
	_, err := p.Start(context.Background())
	if err == nil {
		t.Fatal("expected error when SSH handshake stalls")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Start should time out promptly, took %s", elapsed)
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("provider Done not closed after handshake timeout")
	}
	_ = waitAccepted(t, accepted)
	p.Stop()
}

func TestSrvusStartCanceledDuringHandshake(t *testing.T) {
	accepted, addr := startBlockedHandshake(t)
	oldAddr := srvusServerAddr
	srvusServerAddr = addr
	t.Cleanup(func() { srvusServerAddr = oldAddr })

	p := newTestSrvusProvider(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := p.Start(ctx)
		errCh <- err
	}()

	_ = waitAccepted(t, accepted)
	cancel()

	err := waitProviderResult(t, errCh)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("provider Done not closed after canceled start")
	}
	p.Stop()
}

func TestSrvusStopCancelsHandshake(t *testing.T) {
	accepted, addr := startBlockedHandshake(t)
	oldAddr := srvusServerAddr
	srvusServerAddr = addr
	t.Cleanup(func() { srvusServerAddr = oldAddr })

	p := newTestSrvusProvider(t)
	errCh := make(chan error, 1)
	go func() {
		_, err := p.Start(context.Background())
		errCh <- err
	}()

	_ = waitAccepted(t, accepted)
	p.Stop()

	err := waitProviderResult(t, errCh)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after Stop, got %v", err)
	}
	if !errors.Is(p.Err(), context.Canceled) {
		t.Fatalf("expected stored error context.Canceled, got %v", p.Err())
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("provider Done not closed after Stop canceled handshake")
	}
}

func TestStartAsyncCanBeStoppedDuringHandshake(t *testing.T) {
	accepted, addr := startBlockedHandshake(t)
	oldAddr := srvusServerAddr
	srvusServerAddr = addr
	t.Cleanup(func() { srvusServerAddr = oldAddr })

	root := t.TempDir()
	t.Setenv("CFQT_HOME", root)
	t.Setenv("CFQT_DATA_DIR", filepath.Join(root, "data"))

	st, err := store.Open()
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg, err := st.Add(store.Tunnel{
		Type:   store.TypeSrvus,
		Scheme: "http",
		Host:   "127.0.0.1",
		Port:   8080,
		Name:   "测试隧道",
	})
	if err != nil {
		t.Fatalf("add tunnel: %v", err)
	}

	m := &Manager{st: st, inst: make(map[string]*instance)}
	if err := m.StartAsync(cfg.ID); err != nil {
		t.Fatalf("StartAsync: %v", err)
	}
	_ = waitAccepted(t, accepted)

	stopErr := make(chan error, 1)
	go func() { stopErr <- m.Stop(cfg.ID) }()
	select {
	case err := <-stopErr:
		if err != nil {
			t.Fatalf("Stop during starting: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return promptly while start handshake was blocked")
	}

	state, _, _, _, lastErr := m.getInstance(cfg.ID).snapshot()
	if state != StateStopped {
		t.Fatalf("expected state %q after stop, got %q (lastError=%q)", StateStopped, state, lastErr)
	}
	if lastErr != "" {
		t.Fatalf("expected empty lastError after user stop, got %q", lastErr)
	}
}
