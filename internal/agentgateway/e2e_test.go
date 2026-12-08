// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

//go:build agentgateway_e2e

package agentgateway

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/gorilla/websocket"
	"github.com/hyperlight-dev/lampyr/internal/project"
	"google.golang.org/grpc"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func hostNonLoopbackIP(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			return ipnet.IP.String()
		}
	}
	t.Fatal("no non-loopback IPv4 interface found")
	return ""
}

func TestAgentgatewayEndToEnd(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	router, fc := setupTestRouter(t, project.ExecutionFresh, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				mt, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if err := conn.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			for i := 1; i <= 3; i++ {
				_, _ = fmt.Fprintf(w, "{\"chunk\":%d}\n", i)
				flusher.Flush()
				time.Sleep(30 * time.Millisecond)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"path":%q}`, r.URL.Path)
		}
	}))

	// Dynamic backends block 127.0.0.0/8 SSRF targets while permitting Pod/LAN
	// RFC1918 addresses; serve the mock Home Pod on the host's non-loopback IP.
	upstreamLis, err := net.Listen("tcp", hostNonLoopbackIP(t)+":0")
	if err != nil {
		t.Fatal(err)
	}
	holdStreamDone := make(chan struct{})
	upstreamSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/disconnect":
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			c, _, err := hj.Hijack()
			if err == nil {
				_ = c.Close()
			}
		case "/status503":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("fiber busy"))
		case "/stream-hold":
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			for i := 0; i < 3; i++ {
				_, _ = fmt.Fprintf(w, "{\"seq\":%d}\n", i)
				flusher.Flush()
			}
			select {
			case <-holdStreamDone:
			case <-r.Context().Done():
			}
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				mt, msg, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if err := conn.WriteMessage(mt, msg); err != nil {
					return
				}
			}
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			for i := 1; i <= 3; i++ {
				_, _ = fmt.Fprintf(w, "{\"chunk\":%d}\n", i)
				flusher.Flush()
				time.Sleep(30 * time.Millisecond)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"path":%q,"remote":%q}`, r.URL.Path, r.RemoteAddr)
		}
	})}
	go func() { _ = upstreamSrv.Serve(upstreamLis) }()
	t.Cleanup(func() { _ = upstreamSrv.Close() })
	fc.endpoint = upstreamLis.Addr().String()

	extProcLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wsLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	table := NewTable()
	rules := []RouteRule{
		{
			ID:         "hello",
			External:   true,
			Hostnames:  []string{"hello.default.localhost"},
			PathPrefix: "/",
			Splits: []WeightedSplit{{
				Namespace: "default",
				Revision:  "hello-00001",
				Percent:   100,
			}},
			Timeout: 30 * time.Second,
		},
		{
			ID:         "missing-rev",
			External:   true,
			Hostnames:  []string{"missing.default.localhost"},
			PathPrefix: "/",
			Splits: []WeightedSplit{{
				Namespace: "default",
				Revision:  "missing-00001",
				Percent:   100,
			}},
			Timeout: 30 * time.Second,
		},
		{
			ID:         "svc-mixed",
			External:   true,
			Hostnames:  []string{"svc.default.localhost"},
			PathPrefix: "/",
			Timeout:    15 * time.Second,
			Splits: []WeightedSplit{
				{ServiceHost: "127.0.0.1:19991", H2C: true, Percent: 50, AppendHeaders: map[string]string{"x-split": "h2c"}},
				{ServiceHost: "127.0.0.1:19992", H2C: false, Percent: 50, AppendHeaders: map[string]string{"x-split": "h1"}},
			},
		},
		{
			ID:         "hello-h2c",
			External:   false,
			Hostnames:  []string{"grpc.default.svc.cluster.local"},
			PathPrefix: "/",
			Splits: []WeightedSplit{{
				Namespace: "default",
				Revision:  "hello-00001",
				Percent:   100,
			}},
			Timeout: 30 * time.Second,
			H2C:     true,
		},
	}
	table.Replace(rules)

	grpcSrv := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(grpcSrv, &ExtProcServer{Router: router, Table: table})
	go func() { _ = grpcSrv.Serve(extProcLis) }()
	t.Cleanup(grpcSrv.Stop)

	wsSrv := &http.Server{Handler: &WebSocketHandler{Router: router, Table: table}}
	go func() { _ = wsSrv.Serve(wsLis) }()
	t.Cleanup(func() { _ = wsSrv.Close() })

	probeLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	probeSrv := &http.Server{Handler: router.ProbeHandler()}
	go func() { _ = probeSrv.Serve(probeLis) }()
	t.Cleanup(func() { _ = probeSrv.Close() })

	httpPort := freeTCPPort(t)
	internalPort := freeTCPPort(t)
	adminPort := freeTCPPort(t)
	statsPort := freeTCPPort(t)
	readyPort := freeTCPPort(t)

	cfgBytes, err := RenderConfig(ConfigOptions{
		AdminAddr:       fmt.Sprintf("127.0.0.1:%d", adminPort),
		StatsAddr:       fmt.Sprintf("127.0.0.1:%d", statsPort),
		ReadinessAddr:   fmt.Sprintf("127.0.0.1:%d", readyPort),
		HTTPPort:        httpPort,
		InternalPort:    internalPort,
		ExtProcAddr:     extProcLis.Addr().String(),
		WebSocketAddr:   wsLis.Addr().String(),
		RouterProbeAddr: probeLis.Addr().String(),
		Generation:      "e2egen1",
	}, rules)
	if err != nil {
		t.Fatal(err)
	}

	cfgDir := t.TempDir()
	if err := os.Chmod(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	if _, err := WriteAtomic(cfgPath, cfgBytes); err != nil {
		t.Fatal(err)
	}

	const image = "cr.agentgateway.dev/agentgateway:v1.8.1@sha256:d6298255637ec9712b02287d7eb097dc419dd2093b0946567714b51838b9b695"
	validateOut, err := exec.Command("docker", "run", "--rm", "-v", cfgDir+":/cfg:ro", image, "-f", "/cfg/config.yaml", "--validate-only").CombinedOutput()
	if err != nil {
		t.Fatalf("validate-only failed: %v\n%s\nconfig:\n%s", err, validateOut, cfgBytes)
	}

	ctx, cancel := context.WithCancel(context.Background())
	containerName := fmt.Sprintf("agw-test-%d", time.Now().UnixNano())
	var agwStderr strings.Builder
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", containerName, "--network=host", "-v", cfgDir+":/cfg:ro", image, "-f", "/cfg/config.yaml")
	cmd.Stderr = &agwStderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", containerName).Run()
		cancel()
		_ = cmd.Wait()
	})

	readyURL := fmt.Sprintf("http://127.0.0.1:%d/healthz/ready", readyPort)
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(readyURL)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			_ = exec.Command("docker", "rm", "-f", containerName).Run()
			cancel()
			_ = cmd.Wait()
			t.Fatalf("agentgateway did not become ready at %s; stderr:\n%s", readyURL, agwStderr.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 0. Config generation probe route (proves loaded config generation)
	genReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/__lampyr_config_gen/e2egen1/", internalPort), nil)
	genReq.Host = ConfigProbeHost
	genResp, err := http.DefaultClient.Do(genReq)
	if err != nil {
		t.Fatalf("config generation probe: %v", err)
	}
	_ = genResp.Body.Close()
	if genResp.StatusCode != http.StatusOK {
		t.Fatalf("config generation probe status = %d, want 200", genResp.StatusCode)
	}
	wrongGenReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/__lampyr_config_gen/stale/", internalPort), nil)
	wrongGenReq.Host = ConfigProbeHost
	wrongGenResp, err := http.DefaultClient.Do(wrongGenReq)
	if err != nil {
		t.Fatalf("stale generation probe: %v", err)
	}
	_ = wrongGenResp.Body.Close()
	if wrongGenResp.StatusCode != http.StatusNotFound {
		t.Fatalf("stale generation probe status = %d, want 404", wrongGenResp.StatusCode)
	}

	// 1. Direct HTTP GET + upstream TCP keep-alive across 12 sequential requests
	var prevBody string
	for i := 0; i < 12; i++ {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/hello", httpPort), nil)
		req.Host = "hello.default.localhost"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP GET through agentgateway: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"path":"/hello"`) {
			t.Fatalf("HTTP GET = %d %q", resp.StatusCode, body)
		}
		if resp.Header.Get("X-Fiberd-Clone") != "CREATE" || resp.Header.Get("X-Fiberd-Clone-Ms") == "" {
			t.Fatalf("missing X-Fiberd-Clone headers: %#v", resp.Header)
		}
		if i > 0 && string(body) != prevBody {
			t.Fatalf("upstream keep-alive not reused on req %d: prev=%s cur=%s", i, prevBody, body)
		}
		prevBody = string(body)
	}

	// 1b. Unbuffered live streaming while response remains open
	holdCtx, cancelHold := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelHold()
	holdReq, _ := http.NewRequestWithContext(holdCtx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/stream-hold", httpPort), nil)
	holdReq.Host = "hello.default.localhost"
	holdResp, err := http.DefaultClient.Do(holdReq)
	if err != nil {
		close(holdStreamDone)
		t.Fatalf("stream-hold GET: %v", err)
	}
	if holdResp.StatusCode != http.StatusOK {
		close(holdStreamDone)
		_ = holdResp.Body.Close()
		t.Fatalf("stream-hold status = %d, want 200", holdResp.StatusCode)
	}
	buf := make([]byte, 128)
	nRead, readErr := holdResp.Body.Read(buf)
	if nRead == 0 || (readErr != nil && readErr != io.EOF) || !strings.Contains(string(buf[:nRead]), `{"seq":0}`) {
		close(holdStreamDone)
		_ = holdResp.Body.Close()
		t.Fatalf("stream-hold read before close: n=%d body=%q err=%v", nRead, buf[:nRead], readErr)
	}
	close(holdStreamDone)
	_, _ = io.ReadAll(holdResp.Body)
	_ = holdResp.Body.Close()

	// 1c. Legitimate 503 from Fiber and 503 from ext_proc ImmediateResponse stay 503
	s503Req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status503", httpPort), nil)
	s503Req.Host = "hello.default.localhost"
	s503Resp, err := http.DefaultClient.Do(s503Req)
	if err != nil {
		t.Fatal(err)
	}
	s503Body, _ := io.ReadAll(s503Resp.Body)
	_ = s503Resp.Body.Close()
	if s503Resp.StatusCode != http.StatusServiceUnavailable || string(s503Body) != "fiber busy" {
		t.Fatalf("Fiber 503 = %d %q, want 503 fiber busy", s503Resp.StatusCode, s503Body)
	}
	missReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", httpPort), nil)
	missReq.Host = "missing.default.localhost"
	missResp, err := http.DefaultClient.Do(missReq)
	if err != nil {
		t.Fatal(err)
	}
	missBody, _ := io.ReadAll(missResp.Body)
	_ = missResp.Body.Close()
	if missResp.StatusCode != http.StatusServiceUnavailable || string(missBody) != "Knative Revision is not ready\n" {
		t.Fatalf("missing revision = %d %q, want 503", missResp.StatusCode, missBody)
	}

	// 2. Streaming SSE GET
	streamReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/stream", httpPort), nil)
	streamReq.Host = "hello.default.localhost"
	streamResp, err := http.DefaultClient.Do(streamReq)
	if err != nil {
		t.Fatalf("Stream GET through agentgateway: %v", err)
	}
	streamBody, _ := io.ReadAll(streamResp.Body)
	_ = streamResp.Body.Close()
	for chunk := 1; chunk <= 3; chunk++ {
		want := fmt.Sprintf(`"chunk":%d`, chunk)
		if !strings.Contains(string(streamBody), want) {
			t.Fatalf("stream response missing %s: %q", want, streamBody)
		}
	}

	// 3. WebSocket upgrade
	wsHeaders := http.Header{"Host": []string{"hello.default.localhost"}}
	dialer := websocket.Dialer{}
	wsConn, wsResp, err := dialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/ws", httpPort), wsHeaders)
	if err != nil {
		t.Fatalf("WebSocket through agentgateway: %v (resp=%+v)", err, wsResp)
	}
	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("ping-agw")); err != nil {
		t.Fatal(err)
	}
	_, echoed, err := wsConn.ReadMessage()
	if err != nil || string(echoed) != "ping-agw" {
		t.Fatalf("WebSocket echo = %q, %v", echoed, err)
	}
	_ = wsConn.Close()

	// 4. Upstream premature disconnect (before response headers)
	discReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/disconnect", httpPort), nil)
	discReq.Host = "hello.default.localhost"
	discResp, err := http.DefaultClient.Do(discReq)
	if err != nil {
		t.Fatalf("Disconnect GET through agentgateway: %v", err)
	}
	discBody, _ := io.ReadAll(discResp.Body)
	_ = discResp.Body.Close()
	t.Logf("disconnect response: status=%d headers=%v body=%q", discResp.StatusCode, discResp.Header, discBody)
	if discResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("Disconnect GET status = %d body=%q, want 502", discResp.StatusCode, discBody)
	}

	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		fc.mu.Lock()
		n := len(fc.released)
		fc.mu.Unlock()
		if n == 17 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	t.Fatalf("released %d fibers, want all 17", len(fc.released))
}
