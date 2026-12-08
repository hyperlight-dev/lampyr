// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

package agentgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	consumer "github.com/Azure/fiberd/sdk/go/client"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/gorilla/websocket"
	"github.com/hyperlight-dev/lampyr/internal/fiberdintegration"
	"github.com/hyperlight-dev/lampyr/internal/project"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"
)

type fakeFiberClient struct {
	mu       sync.Mutex
	endpoint string
	clones   int
	released []string
}

func (c *fakeFiberClient) Clone(_ context.Context, _, _ string, _ time.Duration, _ []byte) (consumer.Fiber, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clones++
	return consumer.Fiber{
		ID:       fmt.Sprintf("fiber-%d", c.clones),
		Endpoint: "tcp://" + c.endpoint,
		Kind:     consumer.Create,
	}, nil
}

func (c *fakeFiberClient) Release(_ context.Context, id string, _ bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.released = append(c.released, id)
	return nil
}

type fakeHomeResolver struct {
	client *fakeFiberClient
}

func (r fakeHomeResolver) Resolve(context.Context, string, string) (fiberdintegration.HomeGrant, error) {
	return fiberdintegration.HomeGrant{
		UID:       "grant-1",
		Token:     "token-1",
		MaxFibers: 8,
		Client:    r.client,
	}, nil
}

func (r fakeHomeResolver) Forget(string, string, string) {}
func (r fakeHomeResolver) Retain(map[string]bool)        {}
func (r fakeHomeResolver) Close() error                  { return nil }

func setupTestRouter(t *testing.T, mode string, handler http.Handler) (*fiberdintegration.Router, *fakeFiberClient) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)

	fc := &fakeFiberClient{
		endpoint: strings.TrimPrefix(upstream.URL, "http://"),
	}
	routesDir := t.TempDir()
	execPolicy := project.ExecutionPolicy{Mode: mode}
	if mode == project.ExecutionReuse {
		execPolicy.IdleTimeout = "30s"
	}
	rev := fiberdintegration.RevisionRoute{
		Kind:      "revision",
		Namespace: "default",
		Revision:  "hello-00001",
		Execution: execPolicy,
		Timeout:   "30s",
		Routed:    true,
	}
	raw, err := json.Marshal(rev)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(routesDir, "revision-default_hello-00001.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	router, err := fiberdintegration.NewRouter(fakeHomeResolver{client: fc}, routesDir)
	if err != nil {
		t.Fatal(err)
	}
	router.CacheReuseEndpoints = true
	t.Cleanup(func() { _ = router.Close() })
	return router, fc
}

func TestExtProcAcquiresEndpointAndReleasesFreshFiber(t *testing.T) {
	router, fc := setupTestRouter(t, project.ExecutionFresh, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	table := NewTable()
	table.Replace([]RouteRule{{
		ID:         "route-1",
		External:   true,
		Hostnames:  []string{"hello.default.localhost"},
		PathPrefix: "/",
		Splits: []WeightedSplit{{
			Namespace: "default",
			Revision:  "hello-00001",
			Percent:   100,
		}},
	}})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(grpcServer, &ExtProcServer{
		Router: router,
		Table:  table,
	})
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := extprocv3.NewExternalProcessorClient(conn)
	stream, err := client.Process(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	routeMeta, _ := structpb.NewStruct(map[string]any{"id": "route-1"})
	if err := stream.Send(&extprocv3.ProcessingRequest{
		MetadataContext: &corev3.Metadata{
			FilterMetadata: map[string]*structpb.Struct{
				"lampyr.route": routeMeta,
			},
		},
		Request: &extprocv3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extprocv3.HttpHeaders{
				EndOfStream: true,
				Headers: &corev3.HeaderMap{
					Headers: []*corev3.HeaderValue{
						{Key: ":method", RawValue: []byte("GET")},
						{Key: ":path", RawValue: []byte("/hello")},
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	reqResp, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	gotTarget := reqResp.GetDynamicMetadata().GetFields()["fiberTarget"].GetStringValue()
	if gotTarget != fc.endpoint {
		t.Fatalf("extproc.fiberTarget = %q, want %q", gotTarget, fc.endpoint)
	}

	if err := stream.Send(&extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_ResponseHeaders{
			ResponseHeaders: &extprocv3.HttpHeaders{
				EndOfStream: false,
				Headers: &corev3.HeaderMap{
					Headers: []*corev3.HeaderValue{
						{Key: ":status", RawValue: []byte("200")},
						{Key: "content-length", RawValue: []byte("2")},
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	respResp, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	var sawCloneHeader bool
	for _, h := range respResp.GetResponseHeaders().GetResponse().GetHeaderMutation().GetSetHeaders() {
		if h.GetHeader().GetKey() == "x-fiberd-clone" && string(h.GetHeader().GetRawValue()) == "CREATE" {
			sawCloneHeader = true
		}
	}
	if !sawCloneHeader {
		t.Fatalf("missing x-fiberd-clone response header in %+v", respResp)
	}

	// While ResponseHeaders had EndOfStream=false, the fresh Fiber must NOT
	// be released until ResponseBody{EndOfStream: true} arrives.
	fc.mu.Lock()
	releasedMidBody := len(fc.released)
	fc.mu.Unlock()
	if releasedMidBody != 0 {
		t.Fatalf("fresh fiber was released before response body finished: %v", fc.released)
	}

	if err := stream.Send(&extprocv3.ProcessingRequest{
		Request: &extprocv3.ProcessingRequest_ResponseBody{
			ResponseBody: &extprocv3.HttpBody{
				Body:        []byte("ok"),
				EndOfStream: true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	_ = stream.CloseSend()
	_, _ = stream.Recv()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fc.mu.Lock()
		n := len(fc.released)
		fc.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.released) != 1 || fc.released[0] != "fiber-1" {
		t.Fatalf("fresh fiber released = %v, want [fiber-1]", fc.released)
	}
}

func TestExtProcMidStreamEOFDestroysSingleConcurrencyReuseSlot(t *testing.T) {
	router, fc := setupTestRouter(t, project.ExecutionReuse, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	table := NewTable()
	table.Replace([]RouteRule{{
		ID:         "reuse-c1",
		External:   true,
		Hostnames:  []string{"reuse.default.localhost"},
		PathPrefix: "/",
		Splits: []WeightedSplit{{
			Namespace: "default",
			Revision:  "hello-00001",
			Percent:   100,
		}},
	}})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(grpcServer, &ExtProcServer{Router: router, Table: table})
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := extprocv3.NewExternalProcessorClient(conn)
	stream, err := client.Process(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	routeMeta, _ := structpb.NewStruct(map[string]any{"id": "reuse-c1"})
	if err := stream.Send(&extprocv3.ProcessingRequest{
		MetadataContext: &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{"lampyr.route": routeMeta}},
		Request: &extprocv3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extprocv3.HttpHeaders{
				EndOfStream: true,
				Headers:     &corev3.HeaderMap{Headers: []*corev3.HeaderValue{{Key: ":method", RawValue: []byte("GET")}, {Key: ":path", RawValue: []byte("/slow")}}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	// Half-close the ext_proc stream before response headers arrive (simulating
	// agentgateway dropping tx_req when a client disconnects mid-request).
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	_, _ = stream.Recv()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fc.mu.Lock()
		n := len(fc.released)
		fc.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("c=1 reuse slot was not destroyed on premature ext_proc EOF")
}

func TestWebSocketHandlerHoldsFiberUntilSocketClose(t *testing.T) {
	upgrader := websocket.Upgrader{}
	router, fc := setupTestRouter(t, project.ExecutionFresh, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	table := NewTable()
	table.Replace([]RouteRule{{
		ID:         "ws-route",
		External:   true,
		PathPrefix: "/",
		Splits: []WeightedSplit{{
			Namespace: "default",
			Revision:  "hello-00001",
			Percent:   100,
		}},
	}})
	srv := httptest.NewServer(&WebSocketHandler{Router: router, Table: table})
	t.Cleanup(srv.Close)

	hdr := http.Header{"X-Lampyr-Route-Id": []string{"ws-route"}}
	wsConn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", hdr)
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	if resp.Header.Get("X-Fiberd-Clone") != "CREATE" {
		t.Fatalf("X-Fiberd-Clone = %q, want CREATE", resp.Header.Get("X-Fiberd-Clone"))
	}
	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	_, echoed, err := wsConn.ReadMessage()
	if err != nil || string(echoed) != "hello" {
		t.Fatalf("websocket echo = %q, %v", echoed, err)
	}
	fc.mu.Lock()
	releasedWhileOpen := len(fc.released)
	fc.mu.Unlock()
	if releasedWhileOpen != 0 {
		t.Fatalf("fresh fiber was released while WebSocket remained open: %v", fc.released)
	}

	_ = wsConn.Close()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fc.mu.Lock()
		n := len(fc.released)
		fc.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("fresh fiber was not released after WebSocket closed")
}

func TestExtProcAndWebSocketIgnoreSpoofedKnativeRevisionHeaders(t *testing.T) {
	router, fc := setupTestRouter(t, project.ExecutionFresh, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	table := NewTable()
	table.Replace([]RouteRule{{
		ID:         "public-route",
		External:   true,
		Hostnames:  []string{"public.default.localhost"},
		PathPrefix: "/",
		Splits: []WeightedSplit{{
			Namespace: "default",
			Revision:  "hello-00001",
			Percent:   100,
		}},
	}})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(grpcServer, &ExtProcServer{Router: router, Table: table})
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	client := extprocv3.NewExternalProcessorClient(conn)
	stream, err := client.Process(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	routeMeta, _ := structpb.NewStruct(map[string]any{"id": "public-route"})
	if err := stream.Send(&extprocv3.ProcessingRequest{
		MetadataContext: &corev3.Metadata{
			FilterMetadata: map[string]*structpb.Struct{"lampyr.route": routeMeta},
		},
		Request: &extprocv3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extprocv3.HttpHeaders{
				EndOfStream: true,
				Headers: &corev3.HeaderMap{
					Headers: []*corev3.HeaderValue{
						{Key: ":method", RawValue: []byte("GET")},
						{Key: ":path", RawValue: []byte("/")},
						{Key: "knative-serving-namespace", RawValue: []byte("other-ns")},
						{Key: "knative-serving-revision", RawValue: []byte("secret-rev")},
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetImmediateResponse() != nil {
		t.Fatalf("spoofed headers caused unexpected immediate error: %+v", resp.GetImmediateResponse())
	}
	if got := resp.GetDynamicMetadata().GetFields()["fiberTarget"].GetStringValue(); got != fc.endpoint {
		t.Fatalf("fiberTarget = %q, want %q", got, fc.endpoint)
	}
	_ = stream.CloseSend()

	wsHandler := &WebSocketHandler{Router: router, Table: table}
	wsReq := httptest.NewRequest(http.MethodGet, "/ws", nil)
	wsReq.Header.Set("Knative-Serving-Namespace", "default")
	wsReq.Header.Set("Knative-Serving-Revision", "hello-00001")
	wsRec := httptest.NewRecorder()
	wsHandler.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusBadRequest {
		t.Fatalf("WebSocketHandler without X-Lampyr-Route-Id returned %d, want 400", wsRec.Code)
	}
}

func TestStableRouteIDAndRetiredGraceLookup(t *testing.T) {
	r1 := RouteRule{
		External:   true,
		Hostnames:  []string{"b.example", "a.example"},
		PathPrefix: "/v1",
		Splits:     []WeightedSplit{{Namespace: "ns", Revision: "rev-1", Percent: 100}},
	}
	r2 := RouteRule{
		External:   true,
		Hostnames:  []string{"a.example", "b.example"},
		PathPrefix: "/v1",
		Splits:     []WeightedSplit{{Namespace: "ns", Revision: "rev-1", Percent: 100}},
	}
	id1 := StableRouteID("ing", "ns", "app", r1)
	id2 := StableRouteID("ing", "ns", "app", r2)
	if id1 != id2 {
		t.Fatalf("StableRouteID differed for identical host sets: %q vs %q", id1, id2)
	}
	if hyphenA, hyphenB := StableRouteID("rev", "a-b", "c", r1), StableRouteID("rev", "a", "b-c", r1); hyphenA == hyphenB {
		t.Fatalf("StableRouteID collided for hyphenated namespace/name pairs: %q", hyphenA)
	}
	r1.ID = id1
	table := NewTable()
	table.Replace([]RouteRule{r1})

	r3 := r1
	r3.PathPrefix = "/v2"
	r3.ID = StableRouteID("ing", "ns", "app", r3)
	table.Replace([]RouteRule{r3})

	if got, ok := table.Lookup(id1); !ok || got.PathPrefix != "/v1" {
		t.Fatalf("retired route ID %q not preserved during grace window: ok=%v, rule=%+v", id1, ok, got)
	}
	if got, ok := table.Lookup(r3.ID); !ok || got.PathPrefix != "/v2" {
		t.Fatalf("new route ID %q not found: ok=%v", r3.ID, ok)
	}
}

func TestRenderConfigHTTPRedirectAndMixedProtocolSplit(t *testing.T) {
	redirRule := RouteRule{
		ID:           "redir-1",
		External:     true,
		HTTPRedirect: true,
		Hostnames:    []string{"secure.default.localhost"},
		PathPrefix:   "/",
		Splits:       []WeightedSplit{{Namespace: "default", Revision: "hello-00001", Percent: 100}},
	}
	rendered, err := RenderConfig(ConfigOptions{
		DefaultCert: "/tls/crt",
		DefaultKey:  "/tls/key",
	}, []RouteRule{redirRule})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rendered), "requestRedirect:") || !strings.Contains(string(rendered), "redir-1-http-redirect") {
		t.Fatalf("expected requestRedirect route in rendered config:\n%s", rendered)
	}
	if !strings.Contains(string(rendered), `default(proxy.error.reason, "") == "UpstreamFailure" && response.code == 503 ? 502 : response.code`) {
		t.Fatalf("expected UpstreamFailure 502 status transformation in rendered config:\n%s", rendered)
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	upstreamLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upstreamSrv := &http.Server{
		Protocols: protocols,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Upstream-Proto", r.Proto)
			_, _ = io.WriteString(w, r.Proto)
		}),
	}
	go func() { _ = upstreamSrv.Serve(upstreamLis) }()
	t.Cleanup(func() { _ = upstreamSrv.Close() })

	fc := &fakeFiberClient{endpoint: upstreamLis.Addr().String()}
	routesDir := t.TempDir()
	for _, revName := range []string{"h2c-rev", "h1-rev"} {
		raw, mErr := json.Marshal(fiberdintegration.RevisionRoute{
			Kind:      "revision",
			Namespace: "default",
			Revision:  revName,
			Execution: project.ExecutionPolicy{Mode: project.ExecutionFresh},
			Timeout:   "30s",
			Routed:    true,
		})
		if mErr != nil {
			t.Fatal(mErr)
		}
		if wErr := os.WriteFile(filepath.Join(routesDir, "revision-default_"+revName+".json"), raw, 0o644); wErr != nil {
			t.Fatal(wErr)
		}
	}
	router, err := fiberdintegration.NewRouter(fakeHomeResolver{client: fc}, routesDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = router.Close() })

	table := NewTable()
	table.Replace([]RouteRule{{
		ID:         "mixed-route",
		External:   true,
		PathPrefix: "/",
		Splits: []WeightedSplit{
			{Namespace: "default", Revision: "h2c-rev", H2C: true, Percent: 100},
			{Namespace: "default", Revision: "h1-rev", H2C: false, Percent: 0},
		},
	}})

	wsLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wsSrv := &http.Server{
		Handler:   &WebSocketHandler{Router: router, Table: table},
		Protocols: protocols,
	}
	go func() { _ = wsSrv.Serve(wsLis) }()
	t.Cleanup(func() { _ = wsSrv.Close() })

	h2cTr := &http.Transport{Protocols: new(http.Protocols)}
	h2cTr.Protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: h2cTr, Timeout: 5 * time.Second}

	req, err := http.NewRequest(http.MethodPost, "http://"+wsLis.Addr().String()+"/pkg.Service/Call", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Lampyr-Route-Id", "mixed-route")
	req.Header.Set("Content-Type", "application/grpc")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("h2c request through mixed-protocol server failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "HTTP/2.0" {
		t.Fatalf("h2c response = %d %q, want 200 HTTP/2.0", resp.StatusCode, body)
	}
}
