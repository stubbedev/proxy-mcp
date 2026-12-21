package proxy

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stubbedev/fsd"
)

// TestReloadAddsAndRemovesServers exercises the live-reload diff: a server
// dropped from the config is unmounted and one added to it is mounted, with no
// restart.
func TestReloadAddsAndRemovesServers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	upA := startUpstreamHTTP(t, "A", func(*mcp.Server) {})
	upB := startUpstreamHTTP(t, "B", func(*mcp.Server) {})

	proxyCfg := &MCPProxyConfigV2{Name: "p", Version: "1.0.0", Type: MCPServerTypeStreamable, Options: &OptionsV2{}}
	cfgA := &Config{McpProxy: proxyCfg, McpServers: map[string]*MCPClientConfigV2{"A": streamableCfg(upA.URL)}}
	cfgB := &Config{McpProxy: proxyCfg, McpServers: map[string]*MCPClientConfigV2{"B": streamableCfg(upB.URL)}}

	current := cfgA
	mgr := &proxyManager{
		ctx:        ctx,
		router:     newRouter(),
		tracker:    newReadinessTracker(),
		serverType: MCPServerTypeStreamable,
		loadConfig: func() (*Config, error) { return current, nil },
		proxyCfg:   proxyCfg,
		servers:    make(map[string]*managed),
	}
	defer mgr.closeAll()

	if err := mgr.boot(cfgA); err != nil {
		t.Fatalf("boot: %v", err)
	}
	if mgr.router.match("/A/mcp") == nil {
		t.Fatal("A not mounted after boot")
	}

	current = cfgB
	mgr.reload()
	if mgr.router.match("/A/mcp") != nil {
		t.Fatal("A still mounted after reload removed it")
	}
	if mgr.router.match("/B/mcp") == nil {
		t.Fatal("B not mounted after reload added it")
	}
}

// TestWatchConfigFileReloads covers the fsd-backed config watcher: an in-place
// write and an atomic rename-over-the-config both trigger a reload, and
// canceling the manager context shuts the watcher down.
func TestWatchConfigFileReloads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		update func(t *testing.T, path string)
	}{
		{
			name: "in-place write",
			update: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(`{"v":2}`), 0o600); err != nil {
					t.Fatalf("rewrite config: %v", err)
				}
			},
		},
		{
			name: "atomic replace",
			update: func(t *testing.T, path string) {
				t.Helper()
				tmp := path + ".tmp"
				if err := os.WriteFile(tmp, []byte(`{"v":2}`), 0o600); err != nil {
					t.Fatalf("write temp config: %v", err)
				}
				if err := os.Rename(tmp, path); err != nil {
					t.Fatalf("rename temp config: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			path := writeConfig(t, `{"v":1}`)
			reloads := make(chan struct{}, 4)
			mgr := &proxyManager{
				ctx:        ctx,
				configPath: path,
				loadConfig: func() (*Config, error) {
					reloads <- struct{}{}
					return &Config{}, nil
				},
				servers: make(map[string]*managed),
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				mgr.watchConfigFile()
			}()

			deadline := time.After(5 * time.Second)
			// Retry slower than the watcher's debounce so a write made before
			// the watcher is registered cannot stall the debounce timer forever.
			tick := time.NewTicker(250 * time.Millisecond)
			defer tick.Stop()
			tc.update(t, path)
			for reloaded := false; !reloaded; {
				select {
				case <-reloads:
					reloaded = true
				case <-tick.C:
					tc.update(t, path)
				case <-deadline:
					cancel()
					<-done
					t.Fatal("config change did not trigger a reload")
				}
			}

			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("watchConfigFile did not stop after context cancellation")
			}
		})
	}
}

func TestConfigWatchOverflowReloads(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	reloads := make(chan struct{}, 1)
	mgr := &proxyManager{
		ctx: ctx,
		loadConfig: func() (*Config, error) {
			reloads <- struct{}{}
			return &Config{}, nil
		},
		servers: make(map[string]*managed),
	}

	events := make(chan fsd.Event)
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.consumeConfigWatch(events, errs)
	}()

	errs <- fsd.ErrOverflow
	select {
	case <-reloads:
	case <-time.After(5 * time.Second):
		t.Fatal("ErrOverflow did not trigger a reload")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("consumeConfigWatch did not stop after context cancellation")
	}
}

func TestProxyListenerEqual(t *testing.T) {
	base := &MCPProxyConfigV2{Addr: ":9090", Type: MCPServerTypeStreamable, BaseURL: "http://x"}
	same := &MCPProxyConfigV2{Addr: ":9090", Type: MCPServerTypeStreamable, BaseURL: "http://x", Name: "renamed"}
	diff := &MCPProxyConfigV2{Addr: ":9091", Type: MCPServerTypeStreamable, BaseURL: "http://x"}
	if !proxyListenerEqual(base, same) {
		t.Fatal("name-only change should be listener-equal")
	}
	if proxyListenerEqual(base, diff) {
		t.Fatal("addr change should not be listener-equal")
	}
}
