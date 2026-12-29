package tunnel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalProxyBgWebpOnlyWhenPaused(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "upstream:"+r.URL.Path)
	}))
	defer upstream.Close()

	p := newLocalProxy(upstream.URL)
	addr, err := p.start()
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	defer p.stop()

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(addr + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return resp.StatusCode, string(b)
	}

	// 未暂停：/bg.webp 属于本地服务自身路径，应正常转发
	if code, body := get("/bg.webp"); code != http.StatusOK || body != "upstream:/bg.webp" {
		t.Fatalf("unpaused /bg.webp = %d %q", code, body)
	}

	p.setPaused(true)
	if code, body := get("/bg.webp"); code != http.StatusOK || body != string(bgWebp) {
		t.Fatalf("paused /bg.webp = %d (len %d)", code, len(body))
	}
	if code, body := get("/"); code != http.StatusServiceUnavailable || !strings.Contains(body, "服务维护中") {
		t.Fatalf("paused / = %d", code)
	}

	p.setPaused(false)
	if code, body := get("/bg.webp"); code != http.StatusOK || body != "upstream:/bg.webp" {
		t.Fatalf("resumed /bg.webp = %d %q", code, body)
	}
}
