package store

import (
	"os"
	"path/filepath"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return &Store{path: filepath.Join(t.TempDir(), "tunnels.json")}
}

// blockFlush 把存储文件路径替换为目录，使 flush 的原子重命名必然失败
func blockFlush(t *testing.T, s *Store) {
	t.Helper()
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove store file: %v", err)
	}
	if err := os.Mkdir(s.path, 0o700); err != nil {
		t.Fatalf("create blocking directory: %v", err)
	}
}

func TestAddRollbackWhenFlushFails(t *testing.T) {
	s := newTestStore(t)
	if err := s.flush(); err != nil {
		t.Fatalf("init flush: %v", err)
	}
	blockFlush(t, s)

	_, err := s.Add(Tunnel{Type: TypeQuick, Scheme: "http", Host: "127.0.0.1", Port: 8080})
	if err == nil {
		t.Fatal("expected flush error, got nil")
	}
	if got := s.List(); len(got) != 0 {
		t.Fatalf("memory state not rolled back after failed add: %+v", got)
	}
}

func TestUpdateRollbackWhenFlushFails(t *testing.T) {
	s := newTestStore(t)
	original, err := s.Add(Tunnel{Type: TypeQuick, Scheme: "http", Host: "127.0.0.1", Port: 8080, Name: "原配置"})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	blockFlush(t, s)

	_, err = s.Update(original.ID, Tunnel{Type: TypeQuick, Scheme: "http", Host: "127.0.0.1", Port: 9090, Name: "新配置"})
	if err == nil {
		t.Fatal("expected flush error, got nil")
	}
	got, ok := s.Get(original.ID)
	if !ok {
		t.Fatal("original tunnel missing after failed update")
	}
	if got.Port != original.Port || got.Name != original.Name {
		t.Fatalf("memory state not rolled back after failed update: %+v", got)
	}
}

func TestEnsureSrvusIndexRollbackWhenFlushFails(t *testing.T) {
	s := newTestStore(t)
	added, err := s.Add(Tunnel{Type: TypeQuick, Scheme: "http", Host: "127.0.0.1", Port: 8080})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	blockFlush(t, s)

	if _, err := s.EnsureSrvusIndex(added.ID); err == nil {
		t.Fatal("expected flush error, got nil")
	}
	got, ok := s.Get(added.ID)
	if !ok {
		t.Fatal("tunnel missing after failed EnsureSrvusIndex")
	}
	if got.SrvusIndex != 0 {
		t.Fatalf("SrvusIndex not rolled back: %d", got.SrvusIndex)
	}
}

func TestParseTargetIPv6(t *testing.T) {
	parsed, err := ParseTarget("http://[::1]:8080/app?x=1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if parsed.Host != "::1" {
		t.Fatalf("host = %q, want ::1", parsed.Host)
	}
	if got := parsed.Target(); got != "http://[::1]:8080/app?x=1" {
		t.Fatalf("target = %q", got)
	}
}

func TestNormalizeStripsIPv6Brackets(t *testing.T) {
	tun := Tunnel{Type: TypeQuick, Scheme: "http", Host: "[::1]", Port: 8080}
	if err := tun.Normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if tun.Host != "::1" {
		t.Fatalf("host = %q, want ::1", tun.Host)
	}
	if got := tun.Target(); got != "http://[::1]:8080" {
		t.Fatalf("target = %q", got)
	}
}

func TestTargetIPv4Unchanged(t *testing.T) {
	tun := Tunnel{Scheme: "https", Host: "nas.local", Port: 5666, Path: "/web"}
	if got := tun.Target(); got != "https://nas.local:5666/web" {
		t.Fatalf("target = %q", got)
	}
}

func TestNormalizeKeepsPathForSrvus(t *testing.T) {
	parsed, err := ParseTarget("http://127.0.0.1:19188/@admin")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	parsed.Type = TypeSrvus
	parsed.SrvusIndex = 1
	if err := parsed.Normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if parsed.Path != "/@admin" {
		t.Fatalf("path = %q, want /@admin", parsed.Path)
	}
	if got := parsed.Target(); got != "http://127.0.0.1:19188/@admin" {
		t.Fatalf("target = %q", got)
	}
	if got := parsed.OriginTarget(); got != "http://127.0.0.1:19188" {
		t.Fatalf("origin target = %q", got)
	}
	if got := parsed.PublicURL("https://abc.srv.us/"); got != "https://abc.srv.us/@admin" {
		t.Fatalf("public url = %q", got)
	}
}

func TestNormalizeAddsLeadingSlashAndRejectsFragment(t *testing.T) {
	tun := Tunnel{Type: TypeSrvus, Scheme: "http", Host: "127.0.0.1", Port: 19188, Path: "admin", SrvusIndex: 1}
	if err := tun.Normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if tun.Path != "/admin" {
		t.Fatalf("path = %q, want /admin", tun.Path)
	}
	bad := Tunnel{Type: TypeSrvus, Scheme: "http", Host: "127.0.0.1", Port: 19188, Path: "/admin#x", SrvusIndex: 1}
	if err := bad.Normalize(); err == nil {
		t.Fatal("expected fragment path to be rejected")
	}
}

func TestNamedTunnelPublicURLIgnoresPath(t *testing.T) {
	tun := Tunnel{Type: TypeNamed, Path: "/@admin"}
	if got := tun.PublicURL("https://named.example.com"); got != "https://named.example.com" {
		t.Fatalf("public url = %q", got)
	}
}
