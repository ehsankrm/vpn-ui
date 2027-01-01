package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/xray"
)

func TestCompileFailoverBalancer(t *testing.T) {
	cfg := &xray.Config{
		RouterConfig: []byte(`{"rules":[{"balancerTag":"edge","network":"tcp"}],"balancers":[
			{"tag":"plain","selector":["backup"],"strategy":{"type":"leastPing"}},
			{"tag":"edge","selector":["backup"],"primaryTag":"primary","strategy":{"type":"failover"}}]}`),
		OutboundConfigs: []byte(`[{"tag":"primary"},{"tag":"backup"},{"tag":"vpnui-failover-block"}]`),
		Observatory:     []byte(`{"subjectSelector":["another"],"probeInterval":"7s"}`),
	}
	if err := compileFailoverBalancers(cfg); err != nil {
		t.Fatal(err)
	}
	var routing struct {
		Balancers []struct {
			Selector    []string
			FallbackTag string
		}
	}
	var observer struct {
		SubjectSelector []string
		ProbeInterval   string
	}
	if err := json.Unmarshal(cfg.RouterConfig, &routing); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cfg.Observatory, &observer); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(routing.Balancers[0].Selector) != "[backup]" ||
		fmt.Sprint(routing.Balancers[1].Selector) != "[primary backup]" ||
		routing.Balancers[1].FallbackTag != "vpnui-failover-block-" ||
		fmt.Sprint(observer.SubjectSelector) != "[another primary backup]" || observer.ProbeInterval != "7s" {
		t.Fatalf("unexpected runtime configuration: %s / %s", cfg.RouterConfig, cfg.Observatory)
	}
}

func TestCompileGatewayUsesSharedProbeWhenManagedTunnelIsUnavailable(t *testing.T) {
	cfg := &xray.Config{
		API:             []byte(`{"tag":"api"}`),
		OutboundConfigs: []byte(`[{"tag":"tunnel","protocol":"blackhole"},{"tag":"backup","protocol":"freedom"}]`),
		RouterConfig: []byte(`{"balancers":[{"tag":"edge","primaryTag":"tunnel","selector":["backup"],
			"strategy":{"type":"gateway","settings":{"latencyMs":500,"intervalSeconds":10,"attempts":3,
			"emergencyIntervalSeconds":10,"emergencyAttempts":3,"probeUrl":"invalid legacy value"}}}]}`),
	}
	const testURL = "https://example.test/health"
	if err := compileGatewayBalancers(cfg, testURL, nil); err == nil {
		t.Fatal("a manually configured blackhole should not be accepted as a gateway member")
	}
	if err := compileGatewayBalancers(cfg, testURL, []VpnOutboundConfig{{Tag: "tunnel"}}); err != nil {
		t.Fatalf("an unavailable managed tunnel should not prevent Xray from starting: %v", err)
	}
	var compiled struct{ Balancers []gatewayBalancer }
	if err := json.Unmarshal(cfg.RouterConfig, &compiled); err != nil {
		t.Fatal(err)
	}
	var probe struct{ ProbeURL string }
	if err := json.Unmarshal(compiled.Balancers[0].Strategy.Settings, &probe); err != nil || probe.ProbeURL != testURL {
		t.Fatalf("gateway did not inherit the panel test URL: %q, %v", probe.ProbeURL, err)
	}
}

func TestFailoverRoutesWithPatchedXray(t *testing.T) {
	exerciseBalancerRoutes(t, false)
}

func TestGatewayRoutesWithPatchedXray(t *testing.T) {
	exerciseBalancerRoutes(t, true)
}

func exerciseBalancerRoutes(t *testing.T, gateway bool) {
	t.Helper()
	binary := os.Getenv("VPNUI_TEST_FAILOVER_XRAY")
	if binary == "" {
		t.Skip("VPNUI_TEST_FAILOVER_XRAY is not set")
	}
	type path struct {
		server *httptest.Server
		delay  atomic.Int64
		down   atomic.Bool
	}
	type probeConnectionKey struct{}
	outbounds := []map[string]any{{"tag": "default", "protocol": "blackhole"}}
	paths := make(map[string]*path)
	for _, tag := range []string{"primary", "primary-extra", "backup-a", "backup-b", "emergency-b"} {
		p := &path{}
		p.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/probe" {
				if p.down.Load() {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				time.Sleep(time.Duration(p.delay.Load()) * time.Millisecond)
				if gateway && tag == "primary" {
					// A cold request exceeds the threshold, but subsequent requests
					// on the same connection must keep the primary selected.
					used := r.Context().Value(probeConnectionKey{}).(*atomic.Bool)
					if !used.Swap(true) {
						time.Sleep(160 * time.Millisecond)
					}
					_, _ = fmt.Fprint(w, "ready")
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = fmt.Fprint(w, tag)
		}))
		if gateway && tag == "primary" {
			p.server.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
				return context.WithValue(ctx, probeConnectionKey{}, new(atomic.Bool))
			}
		}
		p.server.Start()
		t.Cleanup(p.server.Close)
		paths[tag] = p
		outbounds = append(outbounds, map[string]any{
			"tag": tag, "protocol": "freedom",
			"settings": map[string]string{"redirect": p.server.Listener.Addr().String()},
		})
	}
	paths["primary"].delay.Store(90)
	paths["backup-a"].delay.Store(20)
	paths["backup-b"].delay.Store(60)
	paths["primary-extra"].delay.Store(200)
	paths["emergency-b"].delay.Store(75)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().(*net.TCPAddr)
	_ = listener.Close()
	rawOutbounds, err := json.Marshal(outbounds)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &xray.Config{
		InboundConfigs: []xray.InboundConfig{{
			Tag: "client", Listen: []byte(`"127.0.0.1"`), Port: address.Port, Protocol: "socks",
			Settings: []byte(`{"auth":"noauth"}`),
		}},
		OutboundConfigs: rawOutbounds,
		RouterConfig: []byte(`{
			"rules":[{"type":"field","inboundTag":["client"],"balancerTag":"edge"}],
			"balancers":[{"tag":"edge","primaryTag":"primary","selector":["backup-a","backup-b"],"strategy":{"type":"failover"}}]}`),
		Observatory: []byte(`{"probeURL":"http://probe.invalid/probe","probeInterval":"100ms","enableConcurrency":true}`),
	}
	if gateway {
		apiListener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		apiAddress := apiListener.Addr().(*net.TCPAddr)
		_ = apiListener.Close()
		cfg.API = []byte(fmt.Sprintf(`{"tag":"api","listen":%q,"services":["StatsService"]}`, apiAddress.String()))
		cfg.RouterConfig = []byte(`{
			"rules":[{"type":"field","domain":["full:round.test"],"balancerTag":"rotation"},{"type":"field","inboundTag":["client"],"balancerTag":"edge"}],
			"balancers":[{"tag":"edge","primaryTag":"primary","selector":["backup-a","backup-b"],
			"strategy":{"type":"gateway","settings":{"latencyMs":150,"intervalSeconds":1,"attempts":2,
			"emergencyIntervalSeconds":1,"emergencyAttempts":2,"emergencyTags":["primary-extra","emergency-b"],
			"probeUrl":"a legacy per-balancer value"}}},
            {"tag":"rotation","selector":["backup-a","backup-b"],"strategy":{"type":"roundRobin"}}]}`)
		if err := compileGatewayBalancers(cfg, "http://probe.invalid/probe", nil); err != nil {
			t.Fatal(err)
		}
		var api xray.XrayAPI
		if err := api.Init(apiAddress.Port); err != nil {
			t.Fatal(err)
		}
		defer api.Close()
		exerciseGatewayTraffic(t, binary, cfg, address.String(), &api, func(tag string, delay int64, down bool) {
			paths[tag].delay.Store(delay)
			paths[tag].down.Store(down)
		})
		return
	}
	if err := compileFailoverBalancers(cfg); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "xray.json")
	if err := os.WriteFile(filename, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	process := exec.CommandContext(ctx, binary, "-c", filename)
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = process.Wait()
	}()
	transport := &http.Transport{
		DisableKeepAlives: true,
		Proxy:             http.ProxyURL(&url.URL{Scheme: "socks5", Host: address.String()}),
	}
	client := &http.Client{Transport: transport, Timeout: 350 * time.Millisecond}
	expect := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		var got string
		for time.Now().Before(deadline) {
			response, err := client.Get("http://target.invalid/traffic")
			got = ""
			if err == nil {
				body, _ := io.ReadAll(response.Body)
				_ = response.Body.Close()
				got = string(body)
			}
			if got == want {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("expected route %q, got %q", want, got)
	}
	expect("primary")
	paths["primary"].down.Store(true)
	expect("backup-a")
	paths["backup-a"].delay.Store(120)
	expect("backup-b")
	paths["primary"].down.Store(false)
	expect("primary")
	paths["primary"].down.Store(true)
	paths["backup-a"].down.Store(true)
	paths["backup-b"].down.Store(true)
	expect("")
}

func exerciseGatewayTraffic(t *testing.T, binary string, cfg *xray.Config, address string, api *xray.XrayAPI, setPath func(string, int64, bool)) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "xray.json")
	if err := os.WriteFile(filename, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	process := exec.CommandContext(ctx, binary, "-c", filename)
	logPath := filepath.Join(t.TempDir(), "xray.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	process.Stdout = logFile
	process.Stderr = logFile
	if err := process.Start(); err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = process.Wait()
		_ = logFile.Close()
		if t.Failed() {
			if out, err := os.ReadFile(logPath); err == nil {
				t.Logf("xray output:\n%s", out)
			}
		}
	}()
	client := &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{
		DisableKeepAlives: true, Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: address}),
	}}
	expect := func(want string) {
		t.Helper()
		deadline := time.Now().Add(7 * time.Second)
		var actual, reported string
		var err error
		for time.Now().Before(deadline) {
			actual = ""
			if response, err := client.Get("http://target.invalid/traffic"); err == nil {
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				actual = string(body)
			}
			call, stop := context.WithTimeout(ctx, 200*time.Millisecond)
			reported, err = api.BalancerTarget(call, "edge")
			stop()
			if err == nil && actual == want && reported == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("expected %q, traffic used %q, API reported %q (%v)", want, actual, reported, err)
	}
	expect("primary")
	readSelections := func() map[string]xray.BalancerSelection {
		t.Helper()
		call, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		selected, err := api.BalancerSelections(call)
		if err != nil {
			t.Fatal(err)
		}
		return selected
	}
	initial := readSelections()
	if initial["edge"].Outbound != "primary" || initial["edge"].At <= 0 || initial["rotation"].At != 0 {
		t.Fatalf("unexpected snapshot before round robin traffic: %+v", initial)
	}
	for _, want := range []string{"backup-a", "backup-b", "backup-a"} {
		response, err := client.Get("http://round.test/traffic")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || string(body) != want {
			t.Fatalf("round robin: want %s, got %s (%v)", want, body, err)
		}
		selection := readSelections()["rotation"]
		if selection.Outbound != want || selection.At <= 0 {
			t.Fatalf("snapshot does not reflect dispatched traffic: %+v", selection)
		}
	}

	setPath("primary", 260, false)
	expect("backup-a")
	setPath("primary", 90, false)
	expect("primary") // recover even while the faster backup remains healthy
	setPath("primary", 260, false)
	expect("backup-a")
	setPath("backup-a", 300, false)
	expect("backup-b")
	for _, tag := range []string{"primary", "backup-a", "backup-b"} {
		setPath(tag, 0, true)
	}
	expect("emergency-b")
	setPath("emergency-b", 270, false)
	expect("primary-extra")
	setPath("backup-a", 30, false)
	setPath("primary", 90, false)
	expect("primary")
	setPath("primary", 0, true)
	expect("backup-a")
	for _, tag := range []string{"backup-a", "primary-extra", "emergency-b"} {
		setPath(tag, 0, true)
	}
	expect("")
	setPath("primary", 90, false)
	expect("primary")
}

func TestGatewaySettingsApplyAndRollbackOnRunningCore(t *testing.T) {
	binary := os.Getenv("VPNUI_TEST_FAILOVER_XRAY")
	if binary == "" {
		t.Skip("VPNUI_TEST_FAILOVER_XRAY is not set")
	}
	absolute, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	newAccountsDB(t)
	t.Setenv("VPNUI_BIN_FOLDER", t.TempDir())
	t.Setenv("VPNUI_LOG_FOLDER", t.TempDir())
	if err := os.Symlink(absolute, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	probes := make(chan string, 10)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case probes <- r.URL.Path:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	baseline := fmt.Sprintf(`{
      "log":{"loglevel":"error"},
      "api":{"tag":"api","services":["RoutingService"]},
      "inbounds":[{"tag":"api","listen":"127.0.0.1","port":%d,"protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}],
      "outbounds":[{"tag":"primary","protocol":"freedom","streamSettings":{"sockopt":{"interface":"vpnui-missing0"}}},{"tag":"backup","protocol":"freedom"}],
      "routing":{"rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"}]}
    }`, port)
	settings := &XraySettingService{}
	core := &XrayService{}
	if err := settings.RepairXrayTemplate(baseline); err != nil {
		t.Fatal(err)
	}
	if err := core.restartXrayLocked(false, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if core.IsXrayRunning() {
			core.StopXray()
			select {
			case <-p.Done():
			case <-time.After(time.Second):
			}
		}
		isManuallyStopped.Store(false)
	})
	initialProcess := p
	gateway := strings.Replace(baseline, `"routing":{`, `"routing":{"balancers":[{"tag":"edge","primaryTag":"primary","selector":["backup"],"strategy":{"type":"gateway","settings":{"latencyMs":100,"intervalSeconds":5,"attempts":1,"emergencyIntervalSeconds":5,"emergencyAttempts":1,"probeUrl":"http://127.0.0.1:1/"}}}],`, 1)
	// Simulate saving with an older panel, then applying that same configuration.
	if err := settings.SaveXraySetting(gateway); err != nil {
		t.Fatal(err)
	}
	if err := settings.SavePanelXraySetting(gateway, target.URL+"/first"); err != nil {
		t.Fatal(err)
	}
	overview, err := core.GatewayStatus(context.Background())
	if err != nil || p == initialProcess || len(overview.Balancers) != 1 || !overview.Balancers[0].Available {
		t.Fatalf("gateway has not reached the running Xray API: %+v, %v", overview, err)
	}
	expectBackup := func(path string) {
		t.Helper()
		deadline := time.Now().Add(7 * time.Second)
		probed := false
		for time.Now().Before(deadline) {
			select {
			case got := <-probes:
				probed = probed || got == path
			default:
			}
			status, err := core.GatewayStatus(context.Background())
			if probed && err == nil && len(status.Balancers) == 1 && status.Balancers[0].Active == "backup" {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("gateway did not probe %q through the backup after the pinned interface failed", path)
	}
	expectBackup("/first")
	if err := settings.SavePanelXraySetting(gateway, target.URL+"/changed"); err != nil {
		t.Fatal(err)
	}
	expectBackup("/changed")

	activeProcess := p
	rejected := strings.Replace(gateway, `"protocol":"freedom"`, `"protocol":"invalid-protocol"`, 1)
	if err := settings.SavePanelXraySetting(rejected, target.URL+"/rejected"); err == nil {
		t.Fatal("invalid core config was accepted")
	}
	actual, err := settings.GetXrayConfigTemplate()
	if err != nil || actual != gateway || p != activeProcess || !core.IsXrayRunning() {
		t.Fatalf("a failed preflight replaced the working configuration: %v", err)
	}
	if saved, err := settings.GetXrayOutboundTestUrl(); err != nil || saved != target.URL+"/changed" {
		t.Fatalf("a failed preflight did not restore the shared outbound test URL: %q, %v", saved, err)
	}
	if err := settings.SavePanelXraySetting(baseline, ""); err != nil {
		t.Fatal(err)
	}
	overview, err = core.GatewayStatus(context.Background())
	if err != nil || len(overview.Balancers) != 0 {
		t.Fatalf("deleted gateway remains active: %+v, %v", overview, err)
	}
}

func TestCompileFailoverBalancersPreservesExplicitObservatoryAndSelectsFastest(t *testing.T) {
	// 1. Explicit 1m / 60s user observatory interval must be preserved when balancer has no custom probeInterval.
	for _, explicit := range []string{"1m", "60s"} {
		cfg := &xray.Config{
			OutboundConfigs: []byte(`[{"tag":"p","protocol":"freedom"},{"tag":"b","protocol":"freedom"}]`),
			RouterConfig:    []byte(`{"balancers":[{"tag":"edge","primaryTag":"p","selector":["b"],"strategy":{"type":"failover"}}]}`),
			Observatory:     []byte(fmt.Sprintf(`{"probeInterval":%q,"probeURL":"https://www.google.com/generate_204"}`, explicit)),
		}
		if err := compileFailoverBalancers(cfg); err != nil {
			t.Fatalf("compileFailoverBalancers(%s): %v", explicit, err)
		}
		var obs map[string]any
		if err := json.Unmarshal(cfg.Observatory, &obs); err != nil {
			t.Fatal(err)
		}
		if obs["probeInterval"] != explicit {
			t.Fatalf("explicit observatory probeInterval %q was overwritten with %v", explicit, obs["probeInterval"])
		}
	}

	// 2. Multiple failover balancers with different probeIntervals pick the fastest when observatory is at default 5s.
	cfgMulti := &xray.Config{
		OutboundConfigs: []byte(`[{"tag":"p","protocol":"freedom"},{"tag":"b","protocol":"freedom"}]`),
		RouterConfig:    []byte(`{"balancers":[{"tag":"e1","primaryTag":"p","selector":["b"],"probeInterval":"15s","strategy":{"type":"failover"}},{"tag":"e2","primaryTag":"p","selector":["b"],"probeInterval":"2s","strategy":{"type":"failover"}}]}`),
		Observatory:     []byte(`{"probeInterval":"5s"}`),
	}
	if err := compileFailoverBalancers(cfgMulti); err != nil {
		t.Fatalf("compileFailoverBalancers(multi): %v", err)
	}
	var obsMulti map[string]any
	if err := json.Unmarshal(cfgMulti.Observatory, &obsMulti); err != nil {
		t.Fatal(err)
	}
	if obsMulti["probeInterval"] != "2s" {
		t.Fatalf("expected fastest probeInterval 2s, got %v", obsMulti["probeInterval"])
	}

	// 3. Invalid probeInterval must be rejected.
	cfgBad := &xray.Config{
		OutboundConfigs: []byte(`[{"tag":"p","protocol":"freedom"},{"tag":"b","protocol":"freedom"}]`),
		RouterConfig:    []byte(`{"balancers":[{"tag":"edge","primaryTag":"p","selector":["b"],"probeInterval":"not-a-duration","strategy":{"type":"failover"}}]}`),
	}
	if err := compileFailoverBalancers(cfgBad); err == nil {
		t.Fatal("expected invalid probeInterval to be rejected")
	}
}
