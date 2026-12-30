package tunnel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"cfquicktunnel/internal/logbuf"
	"cfquicktunnel/internal/store"
)

type baseURLProvider struct {
	baseURL string
	done    chan struct{}
	once    sync.Once
}

func newBaseURLProvider(baseURL string) *baseURLProvider {
	return &baseURLProvider{baseURL: baseURL, done: make(chan struct{})}
}

func (p *baseURLProvider) Start(context.Context) (string, error) { return p.baseURL, nil }
func (p *baseURLProvider) Stop()                                 { p.once.Do(func() { close(p.done) }) }
func (p *baseURLProvider) PID() int                              { return 0 }
func (p *baseURLProvider) Done() <-chan struct{}                 { return p.done }
func (p *baseURLProvider) Err() error                            { return nil }

func TestStartStripsPathForTunnelAndAppendsPathToPublicURL(t *testing.T) {
	var (
		mu       sync.Mutex
		upstream []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstream = append(upstream, r.URL.Path)
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	for _, typ := range []string{store.TypeQuick, store.TypeSrvus} {
		t.Run(typ, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CFQT_DATA_DIR", root)
			st, err := store.Open()
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			parsed, err := store.ParseTarget(srv.URL + "/@admin")
			if err != nil {
				t.Fatalf("parse target: %v", err)
			}
			parsed.Type = typ
			parsed.Name = "路径测试"
			if typ == store.TypeSrvus {
				parsed.SrvusIndex = 1
			}
			cfg, err := st.Add(parsed)
			if err != nil {
				t.Fatalf("add tunnel: %v", err)
			}

			var (
				localAddr string
				prov      *baseURLProvider
			)
			m := &Manager{
				st:   st,
				bin:  &fakeUpdateBinary{},
				inst: make(map[string]*instance),
				newProviderFn: func(_ store.Tunnel, addr string, _ *instance) provider {
					localAddr = addr
					prov = newBaseURLProvider("https://demo.trycloudflare.com")
					return prov
				},
			}
			if err := m.Start(context.Background(), cfg.ID); err != nil {
				t.Fatalf("start: %v", err)
			}
			defer m.Stop(cfg.ID)

			item, err := m.Get(cfg.ID)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if item.URL != "https://demo.trycloudflare.com/@admin" {
				t.Fatalf("public url = %q, want path appended", item.URL)
			}
			if item.Path != "/@admin" || item.Target() != srv.URL+"/@admin" {
				t.Fatalf("saved path/target lost: path=%q target=%q", item.Path, item.Target())
			}
			u, err := url.Parse(localAddr)
			if err != nil {
				t.Fatalf("parse localAddr: %v", err)
			}
			if u.Path != "" || u.RawQuery != "" {
				t.Fatalf("tunnel application address should be stripped of path: %q", localAddr)
			}

			// 公网地址带 /@admin，请求经本地代理后应原样到达本地 /@admin（不能重复拼接路径）
			mu.Lock()
			upstream = nil
			mu.Unlock()
			resp, err := http.Get(localAddr + "/@admin")
			if err != nil {
				t.Fatalf("get proxy: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(body) != "ok" {
				t.Fatalf("proxy response = %q", body)
			}
			mu.Lock()
			got := strings.Join(upstream, ",")
			mu.Unlock()
			if got != "/@admin" {
				t.Fatalf("upstream path = %q, want /@admin", got)
			}
			_ = prov
		})
	}
}

func TestSetInstanceURLAppendsConfiguredPath(t *testing.T) {
	m := &Manager{}
	prov := &fakeLinkProvider{}
	in := &instance{state: StateRunning, url: "https://old.srv.us/@admin", prov: prov, logs: logbuf.New(maxLogLines)}

	m.setInstanceURL(in, prov, "https://new.srv.us", store.Tunnel{Type: store.TypeSrvus, Path: "/@admin"})
	state, got, _, _, _ := in.snapshot()
	if state != StateRunning || got != "https://new.srv.us/@admin" {
		t.Fatalf("updated url = %q state = %q, want path appended", got, state)
	}

	// 命名隧道不拼接本地路径
	m.setInstanceURL(in, prov, "https://named.example.com", store.Tunnel{Type: store.TypeNamed, Path: "/ignored"})
	_, got, _, _, _ = in.snapshot()
	if got != "https://named.example.com" {
		t.Fatalf("named url = %q, want unchanged", got)
	}
}
