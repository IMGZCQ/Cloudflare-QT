package tunnel

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"cfquicktunnel/internal/config"
	"cfquicktunnel/internal/store"
)

func srvusKeyPath() string {
	return filepath.Join(config.SSHDir(), srvusKeyFile)
}

func readSrvusKey(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(srvusKeyPath())
	if err != nil {
		t.Fatalf("read srvus key: %v", err)
	}
	return raw
}

func setupSrvusKey(t *testing.T) []byte {
	t.Helper()
	t.Setenv("CFQT_DATA_DIR", t.TempDir())
	if _, _, err := srvusSSHConfigFiles(); err != nil {
		t.Fatalf("create initial key: %v", err)
	}
	return readSrvusKey(t)
}

func TestSrvusStageAndCommitKey(t *testing.T) {
	oldKey := setupSrvusKey(t)

	stage, err := srvusStageKey()
	if err != nil {
		t.Fatalf("stage key: %v", err)
	}
	staged, err := os.ReadFile(stage)
	if err != nil {
		t.Fatalf("read staged key: %v", err)
	}
	if bytes.Equal(staged, oldKey) {
		t.Fatal("staged key should differ from old key")
	}
	if got := readSrvusKey(t); !bytes.Equal(got, oldKey) {
		t.Fatal("old key changed before commit")
	}

	if err := srvusCommitKey(stage); err != nil {
		t.Fatalf("commit key: %v", err)
	}
	if got := readSrvusKey(t); !bytes.Equal(got, staged) {
		t.Fatal("key not replaced by staged key")
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("staged key file should be removed after commit, stat err=%v", err)
	}
}

func TestSrvusStageKeyFailureKeepsOldKey(t *testing.T) {
	oldKey := setupSrvusKey(t)

	// 用非空目录占用临时文件路径，让写入/重命名新密钥失败
	stagePath := filepath.Join(config.SSHDir(), srvusKeyFile+".next")
	if err := os.MkdirAll(filepath.Join(stagePath, "blocker"), 0o700); err != nil {
		t.Fatalf("create blocker dir: %v", err)
	}

	if _, err := srvusStageKey(); err == nil {
		t.Fatal("expected staging error, got nil")
	}
	if got := readSrvusKey(t); !bytes.Equal(got, oldKey) {
		t.Fatal("old key modified after failed staging")
	}
}

func TestSrvusCommitKeyFailureKeepsOldKey(t *testing.T) {
	oldKey := setupSrvusKey(t)

	stage, err := srvusStageKey()
	if err != nil {
		t.Fatalf("stage key: %v", err)
	}
	if err := os.Remove(stage); err != nil {
		t.Fatalf("remove staged key: %v", err)
	}
	if err := srvusCommitKey(stage); err == nil {
		t.Fatal("expected commit error, got nil")
	}
	if got := readSrvusKey(t); !bytes.Equal(got, oldKey) {
		t.Fatal("old key changed after failed commit")
	}
}

func TestResetSrvusDomainsStageFailureKeepsState(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CFQT_HOME", root)
	t.Setenv("CFQT_DATA_DIR", filepath.Join(root, "data"))

	st, err := store.Open()
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg, err := st.Add(store.Tunnel{Type: store.TypeSrvus, Scheme: "http", Host: "127.0.0.1", Port: 8080})
	if err != nil {
		t.Fatalf("add tunnel: %v", err)
	}
	if _, _, err := srvusSSHConfigFiles(); err != nil {
		t.Fatalf("create initial key: %v", err)
	}
	oldKey := readSrvusKey(t)

	stagePath := filepath.Join(config.SSHDir(), srvusKeyFile+".next")
	if err := os.MkdirAll(filepath.Join(stagePath, "blocker"), 0o700); err != nil {
		t.Fatalf("create blocker dir: %v", err)
	}

	m := &Manager{st: st, inst: make(map[string]*instance)}
	restarted, failed, err := m.ResetSrvusDomains()
	if err == nil {
		t.Fatal("expected reset error, got nil")
	}
	if restarted != 0 || failed != 0 {
		t.Fatalf("expected no restart/failure counts, got restarted=%d failed=%d", restarted, failed)
	}
	if got := readSrvusKey(t); !bytes.Equal(got, oldKey) {
		t.Fatal("old key changed after failed reset")
	}
	got, ok := st.Get(cfg.ID)
	if !ok || got.SrvusIndex != cfg.SrvusIndex || got.Type != store.TypeSrvus {
		t.Fatalf("tunnel config changed after failed reset: %+v", got)
	}
	if state, _, _, _, _ := m.getInstance(cfg.ID).snapshot(); state != "" && state != StateStopped {
		t.Fatalf("unexpected tunnel state %q after failed reset", state)
	}
}
