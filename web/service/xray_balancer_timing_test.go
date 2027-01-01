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
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/xray"
)

func TestCompileFailoverDefaultsToFastProbeInterval(t *testing.T) {
	cfg := &xray.Config{
		RouterConfig: []byte(`{"rules":[{"balancerTag":"edge","network":"tcp"}],"balancers":[
			{"tag":"edge","selector":["backup"],"primaryTag":"primary","strategy":{"type":"failover"}}]}`),
		OutboundConfigs: []byte(`[{"tag":"primary"},{"tag":"backup"}]`),
	}
	if err := compileFailoverBalancers(cfg); err != nil {
		t.Fatal(err)
	}
	var obs struct {
		ProbeInterval string `json:"probeInterval"`
	}
	if err := json.Unmarshal(cfg.Observatory, &obs); err != nil {
		t.Fatal(err)
	}
	if obs.ProbeInterval != "15s" {
		t.Fatalf("default failover probeInterval = %q, want 15s", obs.ProbeInterval)
	}

	// Explicit per-balancer probeInterval overrides observatory default.
	cfgCustom := &xray.Config{
		RouterConfig: []byte(`{"rules":[{"balancerTag":"edge","network":"tcp"}],"balancers":[
			{"tag":"edge","selector":["backup"],"primaryTag":"primary","probeInterval":"3s","strategy":{"type":"failover"}}]}`),
		OutboundConfigs: []byte(`[{"tag":"primary"},{"tag":"backup"}]`),
		Observatory:     []byte(`{"probeInterval":"1m"}`),
	}
	if err := compileFailoverBalancers(cfgCustom); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cfgCustom.Observatory, &obs); err != nil {
		t.Fatal(err)
	}
	if obs.ProbeInterval != "3s" {
		t.Fatalf("custom failover probeInterval = %q, want 3s", obs.ProbeInterval)
	}
}

// TestRealXrayObservatoryFailoverTiming measures real Xray-core observatory
// health-check detection, failover switchover, and primary recovery timings
// using real HTTP servers and real Xray subprocess traffic when XRAY_TRAFFIC_BINARY is set.
func TestRealXrayObservatoryFailoverTiming(t *testing.T) {
	binary := os.Getenv("XRAY_TRAFFIC_BINARY")
	if binary == "" {
		t.Skip("XRAY_TRAFFIC_BINARY is not set")
	}

	runScenario := func(t *testing.T, probeInterval string) (failoverMs int64, recoveryMs int64) {
		t.Helper()
		var primaryDown atomic.Bool
		var primaryDelayMs atomic.Int64
		primaryDelayMs.Store(20)

		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if primaryDown.Load() {
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
				}
				return
			}
			time.Sleep(time.Duration(primaryDelayMs.Load()) * time.Millisecond)
			if r.URL.Path == "/probe" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = fmt.Fprint(w, "primary")
		}))
		defer primarySrv.Close()

		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(80 * time.Millisecond)
			if r.URL.Path == "/probe" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = fmt.Fprint(w, "backup")
		}))
		defer backupSrv.Close()

		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		socksAddr := ln.Addr().String()
		socksPort := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()

		cfg := map[string]any{
			"log": map[string]any{"loglevel": "warning"},
			"inbounds": []any{map[string]any{
				"tag": "in", "listen": "127.0.0.1", "port": socksPort,
				"protocol": "socks", "settings": map[string]any{"auth": "noauth"},
			}},
			"outbounds": []any{
				map[string]any{"tag": "primary", "protocol": "freedom", "settings": map[string]any{"redirect": primarySrv.Listener.Addr().String()}},
				map[string]any{"tag": "backup", "protocol": "freedom", "settings": map[string]any{"redirect": backupSrv.Listener.Addr().String()}},
			},
			"observatory": map[string]any{
				"subjectSelector":   []string{"primary", "backup"},
				"probeURL":          "http://probe.invalid/probe",
				"probeInterval":     probeInterval,
				"enableConcurrency": true,
			},
			"routing": map[string]any{
				"rules":     []any{map[string]any{"type": "field", "inboundTag": []string{"in"}, "balancerTag": "lb"}},
				"balancers": []any{map[string]any{"tag": "lb", "selector": []string{"primary", "backup"}, "strategy": map[string]any{"type": "leastPing"}}},
			},
		}
		raw, _ := json.Marshal(cfg)
		cfgPath := filepath.Join(t.TempDir(), "xray.json")
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "run", "-c", cfgPath)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			cancel()
			_ = cmd.Wait()
		}()

		client := &http.Client{
			Transport: &http.Transport{
				DisableKeepAlives: true,
				Proxy:             http.ProxyURL(&url.URL{Scheme: "socks5", Host: socksAddr}),
			},
			Timeout: 500 * time.Millisecond,
		}

		waitFor := func(want string, timeout time.Duration) time.Duration {
			start := time.Now()
			deadline := start.Add(timeout)
			for time.Now().Before(deadline) {
				resp, err := client.Get("http://target.invalid/ping")
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if string(b) == want {
						return time.Since(start)
					}
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for %q (probeInterval=%s)", want, probeInterval)
			return 0
		}

		// Warmup: primary is faster (20ms vs 80ms), so leastPing selects primary.
		waitFor("primary", 8*time.Second)

		// Fail primary -> measure failover detection + switchover time.
		primaryDown.Store(true)
		failDur := waitFor("backup", 12*time.Second)

		// Recover primary -> measure recovery detection + switchback time.
		primaryDown.Store(false)
		recDur := waitFor("primary", 12*time.Second)
		return failDur.Milliseconds(), recDur.Milliseconds()
	}

	slowFailMs, slowRecMs := runScenario(t, "2s")
	fastFailMs, fastRecMs := runScenario(t, "200ms")
	t.Logf("MEASURED REAL XRAY TIMING: slow(2s)=[failover=%dms, recovery=%dms], fast(200ms)=[failover=%dms, recovery=%dms]",
		slowFailMs, slowRecMs, fastFailMs, fastRecMs)
	if fastFailMs >= slowFailMs {
		t.Fatalf("expected faster probeInterval to detect failure faster: fast=%dms >= slow=%dms", fastFailMs, slowFailMs)
	}
}
