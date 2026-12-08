// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

package agentgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyperlight-dev/lampyr/internal/fiberdintegration"
	netheader "knative.dev/networking/pkg/http/header"
)

// WebSocketHandler handles HTTP/1.1 Upgrade: websocket requests (and mixed
// HTTP/1.1 + h2c split routes) forwarded by agentgateway so the leased Fiber
// stays open for the exact lifetime of the upgraded WebSocket connection.
type WebSocketHandler struct {
	Router       *fiberdintegration.Router
	Table        *Table
	Transport    http.RoundTripper
	H2CTransport http.RoundTripper

	h1Once  sync.Once
	h1Def   http.RoundTripper
	h2cOnce sync.Once
	h2cDef  http.RoundTripper
}

func (h *WebSocketHandler) http1Transport() http.RoundTripper {
	if h.Transport != nil {
		return h.Transport
	}
	h.h1Once.Do(func() {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		tr.MaxIdleConns = 1024
		tr.MaxIdleConnsPerHost = 32
		h.h1Def = tr
	})
	return h.h1Def
}

func (h *WebSocketHandler) h2cTransport() http.RoundTripper {
	if h.H2CTransport != nil {
		return h.H2CTransport
	}
	h.h2cOnce.Do(func() {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		tr.MaxIdleConns = 1024
		tr.MaxIdleConnsPerHost = 32
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		h.h2cDef = tr
	})
	return h.h2cDef
}

type wsObservedBody struct {
	io.ReadWriteCloser
	failed *atomic.Bool
}

func isBenignUpgradeClose(err error) bool {
	return err == nil ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed)
}

func (b *wsObservedBody) Read(p []byte) (int, error) {
	n, err := b.ReadWriteCloser.Read(p)
	if !isBenignUpgradeClose(err) {
		b.failed.Store(true)
	}
	return n, err
}

func (b *wsObservedBody) Write(p []byte) (int, error) {
	n, err := b.ReadWriteCloser.Write(p)
	if !isBenignUpgradeClose(err) {
		b.failed.Store(true)
	}
	return n, err
}

type wsObservedBodyCloseWriter struct {
	*wsObservedBody
	cw interface{ CloseWrite() error }
}

func (b *wsObservedBodyCloseWriter) CloseWrite() error {
	err := b.cw.CloseWrite()
	if !isBenignUpgradeClose(err) {
		b.failed.Store(true)
	}
	return err
}

func observeWSBody(body io.ReadWriteCloser, failed *atomic.Bool) io.ReadWriteCloser {
	obs := &wsObservedBody{ReadWriteCloser: body, failed: failed}
	if cw, ok := body.(interface{ CloseWrite() error }); ok {
		return &wsObservedBodyCloseWriter{wsObservedBody: obs, cw: cw}
	}
	return obs
}

func (h *WebSocketHandler) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	routeID := request.Header.Get("X-Lampyr-Route-Id")
	request.Header.Del("X-Lampyr-Route-Id")
	request.Header.Del("Knative-Serving-Namespace")
	request.Header.Del("Knative-Serving-Revision")

	if h.Table == nil || h.Router == nil {
		http.Error(w, "Knative Route is not ready", http.StatusServiceUnavailable)
		return
	}
	if routeID == "" {
		http.Error(w, "invalid Knative Route selection", http.StatusBadRequest)
		return
	}
	rule, ok := h.Table.Lookup(routeID)
	if !ok {
		http.Error(w, "Knative Route is not ready", http.StatusServiceUnavailable)
		return
	}
	for _, k := range sortedHeaderKeys(rule.Append) {
		request.Header.Set(k, rule.Append[k])
	}
	if rule.RewriteHost != "" {
		request.Host = rule.RewriteHost
		request.Header.Del("Host")
	}
	split, ok := rule.SelectSplit()
	if !ok {
		http.Error(w, "Knative Route has no traffic split", http.StatusServiceUnavailable)
		return
	}
	for _, k := range sortedHeaderKeys(split.AppendHeaders) {
		request.Header.Set(k, split.AppendHeaders[k])
	}
	request.Header.Del("Knative-Serving-Namespace")
	request.Header.Del("Knative-Serving-Revision")
	netheader.RewriteHostOut(request)

	isWSUpgrade := strings.EqualFold(request.Header.Get("Upgrade"), "websocket")
	if split.ServiceHost != "" {
		svcProxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: split.ServiceHost})
		if split.H2C && !isWSUpgrade {
			svcProxy.Transport = h.h2cTransport()
		} else {
			svcProxy.Transport = h.http1Transport()
		}
		svcProxy.FlushInterval = -1
		if rule.Timeout > 0 {
			svcCtx, cancelSvc := context.WithTimeout(request.Context(), rule.Timeout)
			defer cancelSvc()
			request = request.WithContext(svcCtx)
		}
		svcProxy.ServeHTTP(w, request)
		return
	}

	if split.Namespace == "" || split.Revision == "" {
		http.Error(w, "invalid Knative Revision selection", http.StatusBadRequest)
		return
	}

	clientCtx := request.Context()
	var (
		lease   *fiberdintegration.Lease
		failure *fiberdintegration.AcquireFailure
	)
	if isWSUpgrade {
		lease, failure = h.Router.BeginUpgradeAcquisition(
			clientCtx,
			split.Namespace,
			split.Revision,
			request.Method,
			request.URL.RequestURI(),
		)
	} else {
		lease, failure = h.Router.BeginAcquisition(
			clientCtx,
			split.Namespace,
			split.Revision,
			request.Method,
			request.URL.RequestURI(),
		)
	}
	if failure != nil {
		if failure.RetryAfter != "" {
			w.Header().Set("Retry-After", failure.RetryAfter)
		}
		http.Error(w, strings.TrimSuffix(failure.Body, "\n"), failure.Status)
		return
	}

	var upgradeCopyFailed atomic.Bool
	recordedStatus := http.StatusOK
	outcome := fiberdintegration.LeaseOK
	defer func() {
		if !time.Now().Before(lease.Deadline) && outcome == fiberdintegration.LeaseOK {
			if lease.AllowConcurrent {
				outcome = fiberdintegration.LeaseUpstreamFailed
			} else {
				outcome = fiberdintegration.LeaseDestroySlot
			}
			recordedStatus = http.StatusGatewayTimeout
		} else if upgradeCopyFailed.Load() && outcome == fiberdintegration.LeaseOK {
			outcome = fiberdintegration.LeaseUpstreamFailed
		}
		lease.Finish(recordedStatus, outcome)
	}()

	ctx, cancel := context.WithDeadline(clientCtx, lease.Deadline)
	defer cancel()
	request = request.WithContext(ctx)

	target := &url.URL{Scheme: "http", Host: lease.EndpointHostPort}
	proxy := httputil.NewSingleHostReverseProxy(target)
	if split.H2C && !isWSUpgrade {
		proxy.Transport = h.h2cTransport()
	} else {
		proxy.Transport = h.http1Transport()
	}
	proxy.FlushInterval = -1
	proxy.ModifyResponse = func(response *http.Response) error {
		recordedStatus = response.StatusCode
		if response.StatusCode == http.StatusSwitchingProtocols {
			lease.OnWebSocketSwitch()
			if conn, ok := response.Body.(io.ReadWriteCloser); ok {
				response.Body = observeWSBody(conn, &upgradeCopyFailed)
			}
		}
		if _, present := response.Header["Content-Type"]; !present {
			w.Header()["Content-Type"] = nil
		}
		response.Header.Set("X-Fiberd-Clone-Ms", fmt.Sprint(lease.CloneMS))
		response.Header.Set("X-Fiberd-Clone", lease.CloneKind)
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || !time.Now().Before(lease.Deadline) {
			if lease.AllowConcurrent {
				outcome = fiberdintegration.LeaseUpstreamFailed
			} else {
				outcome = fiberdintegration.LeaseDestroySlot
			}
			recordedStatus = http.StatusGatewayTimeout
			http.Error(w, "the Revision's timeout passed before its Fiber answered", http.StatusGatewayTimeout)
			return
		}
		if clientCtx.Err() != nil {
			outcome = cancelOutcome(lease)
			recordedStatus = 499
			return
		}
		outcome = fiberdintegration.LeaseUpstreamFailed
		recordedStatus = http.StatusBadGateway
		http.Error(w, "the Revision's Fiber did not answer", http.StatusBadGateway)
	}
	defer func() {
		if failure := recover(); failure != nil {
			if failure == http.ErrAbortHandler {
				if !time.Now().Before(lease.Deadline) {
					if lease.AllowConcurrent {
						outcome = fiberdintegration.LeaseUpstreamFailed
					} else {
						outcome = fiberdintegration.LeaseDestroySlot
					}
					recordedStatus = http.StatusGatewayTimeout
				} else if clientCtx.Err() != nil {
					outcome = cancelOutcome(lease)
					recordedStatus = 499
				} else {
					outcome = fiberdintegration.LeaseUpstreamFailed
					recordedStatus = http.StatusBadGateway
				}
			}
			panic(failure)
		}
	}()
	proxy.ServeHTTP(w, request)
}
