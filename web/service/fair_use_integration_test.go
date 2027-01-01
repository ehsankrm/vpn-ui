package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

func TestFairUseLiveTraffic(t *testing.T) {
	binary := os.Getenv("XRAY_TRAFFIC_BINARY")
	if os.Getenv("RUN_CORE_TRAFFIC_INTEGRATION") != "1" || binary == "" {
		t.Skip("enable RUN_CORE_TRAFFIC_INTEGRATION=1 with XRAY_TRAFFIC_BINARY")
	}
	for _, protocol := range []model.Protocol{model.VLESS, model.VMESS, model.Trojan, model.Shadowsocks} {
		t.Run(string(protocol), func(t *testing.T) { checkLiveFairUse(t, binary, protocol) })
	}
}

func checkLiveFairUse(t *testing.T, binary string, protocol model.Protocol) {
	path := newLimiterSidecar(t)
	const email = "fair-use-live@example.com"
	const uuid = "3fa85f64-5717-4562-b3fc-2c963f66afa6"
	const payloadSize = 2 * 1024 * 1024
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil || n != payloadSize {
				w.WriteHeader(http.StatusBadRequest)
			}
			return
		}
		io.Copy(w, strings.NewReader(strings.Repeat("x", payloadSize)))
	}))
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr).Port
	ports := make([]int, 2)
	listeners := make([]net.Listener, len(ports))
	for index := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ports[index] = l.Addr().(*net.TCPAddr).Port
		listeners[index] = l
		defer l.Close()
	}
	for _, listener := range listeners {
		listener.Close()
	}
	serverPort, clientPort := ports[0], ports[1]
	inbound := &model.Inbound{UserId: 1, Enable: true, Protocol: protocol, Tag: "fair-use", Port: serverPort,
		Settings: fmt.Sprintf(`{"clients":[{"email":%q,"id":%q,"enable":true,"fairUse":{"thresholdBytes":1048576,"downKBps":512,"upKBps":256}}]}`, email, uuid)}
	db := database.GetDB()
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	traffic := &xray.ClientTraffic{InboundId: inbound.Id, Enable: true, Email: email}
	if err := db.Create(traffic).Error; err != nil {
		t.Fatal(err)
	}
	WriteSpeedLimits()

	const password = "fair-use-test-credential"
	const cipher = "chacha20-ietf-poly1305"
	serverClient := map[string]string{"email": email}
	serverSettings := map[string]any{"clients": []any{serverClient}}
	outboundUser := map[string]string{"id": uuid}
	destination := map[string]any{"address": "127.0.0.1", "port": serverPort, "users": []any{outboundUser}}
	clientSettings := map[string]any{"vnext": []any{destination}}
	switch protocol {
	case model.VLESS:
		serverSettings["decryption"], serverClient["id"] = "none", uuid
		clientSettings = map[string]any{"address": "127.0.0.1", "port": serverPort, "id": uuid, "encryption": "none"}
	case model.VMESS:
		serverClient["id"], outboundUser["security"] = uuid, "aes-128-gcm"
	case model.Trojan:
		serverClient["password"], destination["password"] = password, password
		delete(destination, "users")
		clientSettings = map[string]any{"servers": []any{destination}}
	case model.Shadowsocks:
		serverSettings["method"], serverSettings["network"] = cipher, "tcp"
		serverClient["method"], serverClient["password"] = cipher, password
		destination["method"], destination["password"] = cipher, password
		delete(destination, "users")
		clientSettings = map[string]any{"servers": []any{destination}}
	}
	server := map[string]any{
		"inbounds":  []any{map[string]any{"port": serverPort, "tag": "fair-use", "listen": "127.0.0.1", "protocol": protocol, "settings": serverSettings}},
		"outbounds": []any{map[string]any{"protocol": "freedom", "settings": map[string]any{"ipsBlocked": []string{}, "finalRules": []any{map[string]any{"action": "allow", "ip": []string{"127.0.0.1/32"}}}}}},
	}
	client := map[string]any{
		"inbounds": []any{map[string]any{"port": clientPort, "listen": "127.0.0.1", "protocol": "dokodemo-door",
			"settings": map[string]any{"address": "127.0.0.1", "port": target, "network": "tcp"}}},
		"outbounds": []any{map[string]any{"protocol": protocol, "settings": clientSettings}},
	}
	for i, conf := range []any{server, client} {
		dir := t.TempDir()
		settings := filepath.Join(dir, "config.json")
		data, err := json.Marshal(conf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settings, data, 0600); err != nil {
			t.Fatal(err)
		}
		log, err := os.Create(filepath.Join(dir, "core.log"))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, binary, "run", "-config", settings)
		cmd.Stdout, cmd.Stderr = log, log
		if i == 0 {
			cmd.Env = append(os.Environ(), "XRAY_SPEEDLIMIT_FILE="+path)
		}
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cancel()
			cmd.Wait()
			log.Close()
			if t.Failed() {
				data, _ := os.ReadFile(log.Name())
				t.Logf("core: %s", data)
			}
		})
		deadline := time.Now().Add(5 * time.Second)
		for {
			c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", ports[i]), 100*time.Millisecond)
			if err == nil {
				c.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("core did not listen: %v", err)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	httpClient := http.Client{Timeout: 25 * time.Second, Transport: transport}
	url := fmt.Sprintf("http://127.0.0.1:%d/", clientPort)
	measure := func(method string) float64 {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(strings.Repeat("x", payloadSize))
		}
		req, err := http.NewRequest(method, url, body)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		reply, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, reply.Body)
		reply.Body.Close()
		if err != nil || reply.StatusCode != 200 || (method == http.MethodGet && n != payloadSize) {
			t.Fatalf("transfer: method=%s status=%d bytes=%d error=%v", method, reply.StatusCode, n, err)
		}
		return payloadSize * 8 / time.Since(start).Seconds() / 1000000
	}
	before := measure(http.MethodGet)
	if err := db.Model(traffic).Update("down", 1048576).Error; err != nil {
		t.Fatal(err)
	}
	WriteSpeedLimits()
	time.Sleep(2100 * time.Millisecond)
	down, up := measure(http.MethodGet), measure(http.MethodPost)
	if err := db.Model(traffic).Update("down", 0).Error; err != nil {
		t.Fatal(err)
	}
	WriteSpeedLimits()
	time.Sleep(2100 * time.Millisecond)
	after := measure(http.MethodGet)
	t.Logf("%s loopback Mbps: normal %.2f, limited download %.2f (target 4.19), limited upload %.2f (target 2.10), reset %.2f", protocol, before, down, up, after)
	if down < 2.5 || down > 6.0 || up < 1.3 || up > 3.2 || before < down*2 || after < down*2 {
		t.Fatal("measured rates do not match the fair-use policy and its reset")
	}
}
