// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

package fiberdintegration

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	consumer "github.com/Azure/fiberd/sdk/go/client"
	"github.com/hyperlight-dev/lampyr/internal/project"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestLeaseLifecycleAndCachedReuseMetrics(t *testing.T) {
	router, client, revision := routerFixture(t, project.ExecutionReuse)
	router.CacheReuseEndpoints = true
	forgets := new(atomic.Int32)
	watched := &watchedCountingHome{
		countingCloneHome: &countingCloneHome{FiberClient: client},
		status:            consumer.Status{GrantUID: "grant-1", Latest: consumer.Fence{Epoch: 1}},
		live:              true,
	}
	router.homes = forgetfulHomes{
		testHomeResolver: testHomeResolver{client: watched},
		forgets:          forgets,
	}

	var observed []RequestMetric
	var obsMu sync.Mutex
	router.Observe(func(m RequestMetric) {
		obsMu.Lock()
		observed = append(observed, m)
		obsMu.Unlock()
	})

	for i := 1; i <= 5; i++ {
		lease, failure := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/test")
		if failure != nil {
			t.Fatalf("request %d failed acquisition: %+v", i, failure)
		}
		wantKind := consumer.Create.String()
		if i > 1 {
			wantKind = consumer.Attach.String()
		}
		if lease.CloneKind != wantKind {
			t.Fatalf("request %d CloneKind = %q, want %q", i, lease.CloneKind, wantKind)
		}
		if lease.EndpointHostPort == "" || strings.Contains(lease.EndpointHostPort, "://") {
			t.Fatalf("unexpected EndpointHostPort %q", lease.EndpointHostPort)
		}
		lease.Finish(http.StatusOK, LeaseOK)
		// Calling Finish a second time must be a safe no-op.
		lease.Finish(http.StatusInternalServerError, LeaseDestroySlot)
	}
	if got := watched.clones.Load(); got != 1 {
		t.Fatalf("warm cached reuse made %d Clone RPCs across 5 leases, want 1", got)
	}
	if hits := testutil.ToFloat64(reuseCacheTotal.WithLabelValues(revision.Namespace, revision.Revision, "hit")); hits != 4 {
		t.Fatalf("reuse_cache_total{result=hit} = %v, want 4", hits)
	}
	if misses := testutil.ToFloat64(reuseCacheTotal.WithLabelValues(revision.Namespace, revision.Revision, "miss")); misses != 1 {
		t.Fatalf("reuse_cache_total{result=miss} = %v, want 1", misses)
	}

	// Single-seat client cancellation forces next request through Clone(ATTACH)
	// without forgetting the Home Pod.
	cancelLease, failure := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/canceled")
	if failure != nil {
		t.Fatalf("failed acquisition before cancel: %+v", failure)
	}
	cancelLease.Finish(499, LeaseClientCanceled)
	if forgets.Load() != 0 {
		t.Fatalf("client cancel forgot healthy home %d times, want 0", forgets.Load())
	}

	reverified, failure := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/reverify")
	if failure != nil {
		t.Fatalf("failed acquisition on reverify: %+v", failure)
	}
	defer reverified.Finish(http.StatusOK, LeaseOK)
	if got := watched.clones.Load(); got != 2 {
		t.Fatalf("Clone RPCs after client cancel reverify = %d, want 2", got)
	}
	reverified.Finish(http.StatusOK, LeaseOK)

	// Cached upstream failure invalidates cached endpoint without forgetting home.
	cachedAgain, failure := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/broken")
	if failure != nil {
		t.Fatalf("failed acquisition before upstream failure: %+v", failure)
	}
	cachedAgain.Finish(http.StatusBadGateway, LeaseUpstreamFailed)
	if forgets.Load() != 0 {
		t.Fatalf("cached upstream failure forgot home %d times, want 0", forgets.Load())
	}

	nextLease, failure := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/recovered")
	if failure != nil {
		t.Fatalf("failed acquisition after recovery: %+v", failure)
	}
	nextLease.Finish(http.StatusOK, LeaseOK)
	if got := watched.clones.Load(); got != 3 {
		t.Fatalf("Clone RPCs after upstream failure recovery = %d, want 3", got)
	}

	obsMu.Lock()
	totalObserved := len(observed)
	obsMu.Unlock()
	if totalObserved != 9 {
		t.Fatalf("observed %d RequestMetrics, want 9 (one per Lease despite duplicate Finish calls)", totalObserved)
	}

	// BeginUpgradeAcquisition synchronously re-verifies cached reuse slots via
	// Clone(ATTACH) and records result="reverify".
	upLease, failure := router.BeginUpgradeAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/ws")
	if failure != nil {
		t.Fatalf("BeginUpgradeAcquisition failed: %+v", failure)
	}
	upLease.Finish(http.StatusOK, LeaseOK)
	if got := watched.clones.Load(); got != 4 {
		t.Fatalf("Clone RPCs after BeginUpgradeAcquisition = %d, want 4", got)
	}
	// Cached lease exposes Cached()=true and supports on-demand Reverify() when a
	// caller's per-Fiber connection pool misses.
	missLease, failure := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/pool-miss")
	if failure != nil {
		t.Fatalf("BeginAcquisition failed: %+v", failure)
	}
	defer missLease.Finish(http.StatusOK, LeaseOK)
	if !missLease.Cached() {
		t.Fatal("expected Cached()=true on warm reuse lease")
	}
	verifiedHP, revFail := missLease.Reverify(context.Background())
	if revFail != nil || verifiedHP == "" {
		t.Fatalf("Lease.Reverify failed: hp=%q fail=%+v", verifiedHP, revFail)
	}
	if missLease.Cached() {
		t.Fatal("expected Cached()=false after Reverify")
	}
	missLease.Finish(http.StatusOK, LeaseOK)
	if got := watched.clones.Load(); got != 5 {
		t.Fatalf("Clone RPCs after Lease.Reverify = %d, want 5", got)
	}
	if rev := testutil.ToFloat64(reuseCacheTotal.WithLabelValues(revision.Namespace, revision.Revision, "reverify")); rev != 2 {
		t.Fatalf("reuse_cache_total{result=reverify} = %v, want 2", rev)
	}

	// Concurrent Reverify vs Finish on cached leases must never race or leak proxying/busy gauges.
	for range 10 {
		raceLease, raceFail := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/race-rev-fin")
		if raceFail != nil {
			t.Fatal(raceFail)
		}
		var rwg sync.WaitGroup
		rwg.Go(func() { _, _ = raceLease.Reverify(context.Background()) })
		rwg.Go(func() { raceLease.Finish(http.StatusOK, LeaseOK) })
		rwg.Wait()
	}
	if busy := testutil.ToFloat64(fibersBusy.WithLabelValues(revision.Namespace, revision.Revision)); busy != 0 {
		t.Fatalf("fibers_busy leaked after concurrent Reverify/Finish = %v, want 0", busy)
	}
}

func TestLeaseMultiConcurrentCoalescing(t *testing.T) {
	router, client, revision := routerFixture(t, project.ExecutionReuse)
	router.CacheReuseEndpoints = true
	poolKey := revision.Namespace + "/" + revision.Revision
	zero := int64(0)
	router.mu.Lock()
	rev := router.revisions[poolKey]
	rev.ContainerConcurrency = &zero
	router.revisions[poolKey] = rev
	router.mu.Unlock()

	baseHome := &watchedCountingHome{
		countingCloneHome: &countingCloneHome{FiberClient: client},
		status:            consumer.Status{GrantUID: "grant-1", Latest: consumer.Fence{Epoch: 1}},
		live:              true,
	}
	releaseCold := make(chan struct{})
	var releaseColdOnce sync.Once
	unblockCold := func() { releaseColdOnce.Do(func() { close(releaseCold) }) }
	t.Cleanup(unblockCold)
	var entered atomic.Int32
	bothEntered := make(chan struct{})
	home := &gatedCloneHome{
		watchedCountingHome: baseHome,
		onClone: func(ctx context.Context) {
			if entered.Add(1) == 2 {
				close(bothEntered)
			}
			select {
			case <-releaseCold:
			case <-ctx.Done():
			}
		},
	}
	router.homes = testHomeResolver{client: home}

	const concurrency = 16
	var wg sync.WaitGroup
	errs := make(chan string, concurrency)
	allLeased := make(chan struct{})
	var leasedCount atomic.Int32
	barrier := make(chan struct{})
	var barrierOnce sync.Once
	unblockBarrier := func() { barrierOnce.Do(func() { close(barrier) }) }
	t.Cleanup(unblockBarrier)
	for range concurrency {
		wg.Go(func() {
			l, fail := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/multi")
			if fail != nil {
				errs <- fmt.Sprintf("%+v", fail)
				return
			}
			if !l.AllowConcurrent {
				errs <- "expected AllowConcurrent=true on multi-concurrent reuse lease"
			}
			if leasedCount.Add(1) == concurrency {
				close(allLeased)
			}
			<-barrier
			l.Finish(http.StatusOK, LeaseOK)
		})
	}
	select {
	case <-bothEntered:
	case e := <-errs:
		unblockCold()
		unblockBarrier()
		t.Fatalf("cold clone failed before both slots entered: %s", e)
	case <-time.After(2 * time.Second):
		unblockCold()
		unblockBarrier()
		t.Fatal("timed out waiting for both cold Clone RPCs to enter")
	}
	waitDeadline := time.Now().Add(2 * time.Second)
	for {
		router.mu.RLock()
		pool := router.pools[poolKey]
		router.mu.RUnlock()
		var active int
		if pool != nil {
			pool.mu.Lock()
			for _, s := range pool.slots {
				active += s.active
			}
			pool.mu.Unlock()
		}
		if active == concurrency {
			break
		}
		if time.Now().After(waitDeadline) {
			unblockCold()
			unblockBarrier()
			t.Fatalf("timed out waiting for %d seats to join 2 slots (got %d)", concurrency, active)
		}
		time.Sleep(time.Millisecond)
	}
	unblockCold()
	select {
	case <-allLeased:
	case e := <-errs:
		unblockBarrier()
		t.Fatalf("multi-concurrent lease failed before barrier: %s", e)
	case <-time.After(2 * time.Second):
		unblockBarrier()
		t.Fatalf("timed out waiting for %d leases to complete acquisition", concurrency)
	}
	if busy := testutil.ToFloat64(fibersBusy.WithLabelValues(revision.Namespace, revision.Revision)); busy != 2 {
		unblockBarrier()
		t.Fatalf("fibers_busy during 16 concurrent leases = %v, want 2", busy)
	}
	unblockBarrier()
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("multi-concurrent lease failed: %s", e)
	}
	if got := baseHome.clones.Load(); got != 2 {
		t.Fatalf("Clone RPCs for 16 concurrent leases across 2 slots = %d, want 2", got)
	}
	if busy := testutil.ToFloat64(fibersBusy.WithLabelValues(revision.Namespace, revision.Revision)); busy != 0 {
		t.Fatalf("fibers_busy after leases finished = %v, want 0", busy)
	}
}

func TestLeaseWebSocketSessionMetrics(t *testing.T) {
	router, _, revision := routerFixture(t, project.ExecutionFresh)

	// 1. Clean client-closed WebSocket session -> outcome="closed".
	clientCtx, cancelClient := context.WithCancel(context.Background())
	l1, f1 := router.BeginAcquisition(clientCtx, revision.Namespace, revision.Revision, http.MethodGet, "/ws")
	if f1 != nil {
		t.Fatal(f1)
	}
	l1.OnWebSocketSwitch()
	if active := testutil.ToFloat64(websocketSessions.WithLabelValues(revision.Namespace, revision.Revision)); active != 1 {
		t.Fatalf("websocket_sessions while open = %v, want 1", active)
	}
	cancelClient()
	l1.Finish(http.StatusSwitchingProtocols, LeaseClientCanceled)
	if active := testutil.ToFloat64(websocketSessions.WithLabelValues(revision.Namespace, revision.Revision)); active != 0 {
		t.Fatalf("websocket_sessions after Finish = %v, want 0", active)
	}

	// 2. Upstream error on WebSocket -> outcome="error".
	l2, f2 := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/ws")
	if f2 != nil {
		t.Fatal(f2)
	}
	l2.OnWebSocketSwitch()
	l2.Finish(http.StatusBadGateway, LeaseUpstreamFailed)
	// Calling OnWebSocketSwitch after Finish must not leak websocket_sessions.
	l2.OnWebSocketSwitch()
	if active := testutil.ToFloat64(websocketSessions.WithLabelValues(revision.Namespace, revision.Revision)); active != 0 {
		t.Fatalf("websocket_sessions leaked after late OnWebSocketSwitch = %v, want 0", active)
	}

	body := scrape()
	for _, want := range []string{
		fmt.Sprintf(`lampyr_router_websocket_session_duration_seconds_count{namespace=%q,outcome="closed",revision=%q} 1`, revision.Namespace, revision.Revision),
		fmt.Sprintf(`lampyr_router_websocket_session_duration_seconds_count{namespace=%q,outcome="error",revision=%q} 1`, revision.Namespace, revision.Revision),
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing metric %s in:\n%s", want, lines(body, revision.Revision))
		}
	}

	// 3. Concurrent OnWebSocketSwitch vs Finish must be race-free and end at 0.
	l3, f3 := router.BeginAcquisition(context.Background(), revision.Namespace, revision.Revision, http.MethodGet, "/ws-race")
	if f3 != nil {
		t.Fatal(f3)
	}
	var rwg sync.WaitGroup
	rwg.Go(func() { l3.OnWebSocketSwitch() })
	rwg.Go(func() { l3.Finish(http.StatusOK, LeaseOK) })
	rwg.Wait()
	if active := testutil.ToFloat64(websocketSessions.WithLabelValues(revision.Namespace, revision.Revision)); active != 0 {
		t.Fatalf("websocket_sessions after concurrent switch/finish = %v, want 0", active)
	}
}

func TestProbeHandlerReadinessAndProxyRejection(t *testing.T) {
	router, _, revision := routerFixture(t, project.ExecutionFresh)
	h := router.ProbeHandler()

	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", healthRec.Code)
	}

	router.SetReady(false)
	notReadyRec := httptest.NewRecorder()
	h.ServeHTTP(notReadyRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if notReadyRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz when SetReady(false) = %d, want 503", notReadyRec.Code)
	}

	router.SetReady(true)
	readyRec := httptest.NewRecorder()
	h.ServeHTTP(readyRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if readyRec.Code != http.StatusOK {
		t.Fatalf("/readyz when SetReady(true) = %d, want 200", readyRec.Code)
	}

	genRec := httptest.NewRecorder()
	h.ServeHTTP(genRec, httptest.NewRequest(http.MethodGet, "/__lampyr_config_gen/42", nil))
	if genRec.Code != http.StatusOK {
		t.Fatalf("/__lampyr_config_gen/42 = %d, want 200", genRec.Code)
	}

	proxyReq := revisionRequest(http.MethodGet, "/secret", revision)
	proxyRec := httptest.NewRecorder()
	h.ServeHTTP(proxyRec, proxyReq)
	if proxyRec.Code != http.StatusNotFound {
		t.Fatalf("ProbeHandler served proxy request with status %d, want 404", proxyRec.Code)
	}

	// Controller-driven NewRouter(homes, "") must start unready until SetReady(true).
	ctrlRouter, err := NewRouter(testHomeResolver{client: &testFiberClient{}}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlRouter.Close()
	ctrlRec := httptest.NewRecorder()
	ctrlRouter.ProbeHandler().ServeHTTP(ctrlRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ctrlRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("NewRouter(homes, \"\") /readyz = %d before initial sync, want 503", ctrlRec.Code)
	}
}
