// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

// This helper runs inside an explicitly selected disposable Kind node.
package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type payload struct {
	Workload   string `json:"workload"`
	ID         string `json:"id"`
	Instance   string `json:"instance"`
	Connection int    `json:"connection"`
	Sequence   int    `json:"sequence"`
}

func event(name string, data any) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"event": name, "time": time.Now().UTC(), "data": data,
	})
}

func checkPayload(data []byte, marker, id string) (payload, error) {
	var p payload
	if err := json.Unmarshal(data, &p); err != nil {
		return p, err
	}
	if p.Workload != marker || p.ID != id {
		return p, fmt.Errorf("wrong payload: %s", data)
	}
	return p, nil
}

func request(client *http.Client, base, namespace, revision, path string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Host = fmt.Sprintf("%s.%s.svc.cluster.local", revision, namespace)
	return client.Do(req)
}

func sockets(root string, port int) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(root), "net/tcp"))
	if err != nil {
		return nil, err
	}
	var rows []string
	for _, line := range strings.Split(string(data), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		_, hexPort, _ := strings.Cut(fields[1], ":")
		p, err := strconv.ParseInt(hexPort, 16, 32)
		if err != nil {
			return nil, err
		}
		if int(p) == port || (port == 0 && p >= 30000 && p <= 32767) {
			rows = append(rows, line)
		}
	}
	return rows, nil
}

func relayOpen(rows []string) bool {
	for _, row := range rows {
		state := strings.Fields(row)[3]
		// CLOSE_WAIT still owns a server socket after the peer sends FIN.
		if state == "01" || state == "0A" || state == "08" {
			return true
		}
	}
	return false
}

var errCloseFrame = errors.New("WebSocket close frame")

func frame(reader *bufio.Reader) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	if header[0]&15 == 8 {
		return nil, errCloseFrame
	}
	if header[0] != 0x81 || header[1]&0x80 != 0 {
		return nil, fmt.Errorf("unexpected frame %x", header)
	}
	size := int(header[1] & 127)
	switch size {
	case 126:
		var extra [2]byte
		if _, err := io.ReadFull(reader, extra[:]); err != nil {
			return nil, err
		}
		size = int(binary.BigEndian.Uint16(extra[:]))
	case 127:
		return nil, fmt.Errorf("unexpected 64-bit frame")
	}
	if size > 4096 {
		return nil, fmt.Errorf("frame too large: %d", size)
	}
	data := make([]byte, size)
	_, err := io.ReadFull(reader, data)
	return data, err
}

func held(base, namespace, revision, marker, mode string) (func(), <-chan error, error) {
	var reader *bufio.Reader
	var closeClient func()
	client := &http.Client{Timeout: 25 * time.Second, Transport: &http.Transport{}}
	if mode == "stream" {
		res, err := request(client, base, namespace, revision, "/stream?id=held-stream")
		if err != nil {
			return nil, nil, err
		}
		closeClient = func() { _ = res.Body.Close(); client.CloseIdleConnections() }
		if res.StatusCode != 200 {
			closeClient()
			return nil, nil, fmt.Errorf("stream HTTP %d", res.StatusCode)
		}
		reader = bufio.NewReader(res.Body)
	} else {
		u, err := url.Parse(base)
		if err != nil {
			return nil, nil, err
		}
		conn, err := net.DialTimeout("tcp", u.Host, 3*time.Second)
		if err != nil {
			return nil, nil, err
		}
		closeClient = func() { _ = conn.Close() }
		_ = conn.SetDeadline(time.Now().Add(25 * time.Second))
		req, _ := http.NewRequest(http.MethodGet, base+"/ws?id=held-websocket", nil)
		key := "cm91dGVyLWUyZS1wcm9iZQ=="
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", key)
		req.Host = fmt.Sprintf("%s.%s.svc.cluster.local", revision, namespace)
		if err := req.Write(conn); err != nil {
			closeClient()
			return nil, nil, err
		}
		reader = bufio.NewReader(conn)
		res, err := http.ReadResponse(reader, req)
		if err != nil {
			closeClient()
			return nil, nil, err
		}
		digest := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		if res.StatusCode != 101 || res.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(digest[:]) {
			closeClient()
			return nil, nil, fmt.Errorf("invalid WebSocket upgrade: HTTP %d", res.StatusCode)
		}
	}
	read := func(sequence int) error {
		var data []byte
		var err error
		if mode == "stream" {
			data, err = reader.ReadBytes('\n')
		} else {
			data, err = frame(reader)
		}
		if err != nil {
			return err
		}
		p, err := checkPayload(data, marker, "held-"+mode)
		if err == nil && p.Sequence != sequence {
			err = fmt.Errorf("sequence = %d, want %d", p.Sequence, sequence)
		}
		if err == nil {
			event("held-payload", p)
		}
		return err
	}
	for i := 0; i < 3; i++ {
		if err := read(i); err != nil {
			closeClient()
			return nil, nil, err
		}
	}
	ended := make(chan error, 1)
	go func() {
		for i := 3; ; i++ {
			if err := read(i); err != nil {
				event("held-peer-ended", err.Error())
				ended <- err
				return
			}
		}
	}()
	return closeClient, ended, nil
}

func revoked(root, uid string, audit *os.File) error {
	reader := bufio.NewReader(audit)
	denySeen, auditSeen := false, false
	pending := ""
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		data, err := os.ReadFile(filepath.Join(root, "var/lib/fiberd/private/revoked.json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && !denySeen {
			var entries map[string]time.Time
			if err := json.Unmarshal(data, &entries); err != nil {
				return err
			}
			if _, ok := entries[uid]; ok {
				denySeen = true
				event("deny-list-observed", uid)
			}
		}
		for {
			line, err := reader.ReadString('\n')
			pending += line
			if err != nil {
				if err != io.EOF {
					return err
				}
				break
			}
			var rec struct {
				Event string                    `json:"event"`
				Fence struct{ GrantUID string } `json:"fence"`
			}
			if err := json.Unmarshal([]byte(pending), &rec); err != nil {
				return err
			}
			if rec.Fence.GrantUID == uid {
				event("audit-observed", json.RawMessage(pending))
				if rec.Event == "revoke" {
					auditSeen = true
				}
				if rec.Event == "redeliver" {
					return fmt.Errorf("grant redelivered")
				}
			}
			pending = ""
		}
		if denySeen && auditSeen {
			return nil
		}
		time.Sleep(time.Millisecond)
	}
	return fmt.Errorf("missing revoke evidence: deny=%t audit=%t", denySeen, auditSeen)
}

const noFiberBody = "no Fiber is available for this Revision\n"

func acceptPostRevoke(status int, body string, invalidationBudget *int) (bool, bool) {
	if status == 503 && body == noFiberBody {
		return false, true
	}
	if invalidationBudget != nil && *invalidationBudget > 0 && status == 502 && strings.TrimSpace(body) == "connection refused" {
		*invalidationBudget--
		return true, true
	}
	return false, false
}

func connection(root, base, namespace, revision, marker, mode string, cacheEnabled bool) error {
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	var previous payload
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("warm-%d", i)
		res, err := request(client, base, namespace, revision, "/?id="+id)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			return err
		}
		if res.StatusCode != 200 {
			return fmt.Errorf("warm HTTP %d: %s", res.StatusCode, data)
		}
		p, err := checkPayload(data, marker, id)
		if err != nil {
			return err
		}
		event("warm", p)
		if i == 11 && (p.Instance == "" || p.Connection == 0 || p.Instance != previous.Instance || p.Connection != previous.Connection) {
			return fmt.Errorf("upstream keep-alive not established: %+v then %+v", previous, p)
		}
		previous = p
		time.Sleep(100 * time.Millisecond)
	}
	var ended <-chan error
	var closeClient func()
	if mode != "idle" {
		var err error
		heldMode := strings.TrimSuffix(mode, "-half-open")
		closeClient, ended, err = held(base, namespace, revision, marker, heldMode)
		if err != nil {
			return err
		}
		defer closeClient()
	}
	rows, err := sockets(root, 0)
	if err != nil {
		return err
	}
	port := 0
	for _, row := range rows {
		fields := strings.Fields(row)
		if fields[3] == "01" {
			_, hexPort, _ := strings.Cut(fields[1], ":")
			p, _ := strconv.ParseInt(hexPort, 16, 32)
			if port != 0 && port != int(p) {
				return fmt.Errorf("ambiguous relay: %v", rows)
			}
			port = int(p)
		}
	}
	if port == 0 {
		return fmt.Errorf("no established upstream relay: %v", rows)
	}
	event("relay-before", rows)
	grants, err := filepath.Glob(filepath.Join(root, "run/fiberd/grants/*.jwt"))
	if err != nil || len(grants) != 1 {
		return fmt.Errorf("expected one grant: %v (%v)", grants, err)
	}
	uid := strings.TrimSuffix(filepath.Base(grants[0]), ".jwt")
	audit, err := os.Open(filepath.Join(root, "var/lib/fiberd/private/audit.jsonl"))
	if err != nil {
		return err
	}
	defer audit.Close()
	if _, err := audit.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	select {
	case err := <-ended:
		return fmt.Errorf("held relay closed before revoke: %w", err)
	default:
	}
	event("grant-unlink-start", uid)
	if err := os.Remove(grants[0]); err != nil {
		return err
	}
	event("grant-unlink-returned", uid)
	if err := revoked(root, uid, audit); err != nil {
		return err
	}
	if ended != nil {
		select {
		case err := <-ended:
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) &&
				!errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, errCloseFrame) {
				return fmt.Errorf("not a peer closure: %w", err)
			}
		case <-time.After(3 * time.Second):
			return fmt.Errorf("held relay did not close")
		}
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		rows, err = sockets(root, port)
		if err != nil {
			return err
		}
		if !relayOpen(rows) {
			event("relay-closed", rows)
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("relay still owns an open server socket: %v", rows)
		}
		time.Sleep(10 * time.Millisecond)
	}
	invalidationBudget := 0
	if cacheEnabled {
		invalidationBudget = 1
	}
	if closeClient != nil {
		if mode == "websocket-half-open" {
			diagnostic := &http.Client{Timeout: time.Second}
			res, err := request(diagnostic, base, namespace, revision, "/?id=half-open-diagnostic")
			if err != nil {
				event("half-open-diagnostic", map[string]any{"error": err.Error()})
				if !errors.Is(err, context.DeadlineExceeded) {
					return err
				}
			} else {
				data, readErr := io.ReadAll(res.Body)
				_ = res.Body.Close()
				event("half-open-diagnostic", map[string]any{"status": res.StatusCode, "body": string(data)})
				consumed, ok := acceptPostRevoke(res.StatusCode, string(data), &invalidationBudget)
				if readErr != nil || !ok {
					return fmt.Errorf("half-open diagnostic HTTP %d: %s (%v)", res.StatusCode, data, readErr)
				}
				if consumed {
					time.Sleep(25 * time.Millisecond)
				}
			}
			diagnostic.CloseIdleConnections()
		}
		// Check server sockets before client closure can cause their teardown.
		// Then release the half-open WebSocket before checking availability.
		closeClient()
		event("held-client-closed", nil)
	}
	for i, exact503s := 0, 0; exact503s < 10; i++ {
		res, err := request(client, base, namespace, revision, fmt.Sprintf("/?id=post-revoke-%d", i))
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(res.Body)
		_ = res.Body.Close()
		event("post-revoke", map[string]any{"status": res.StatusCode, "body": string(data)})
		consumed, ok := acceptPostRevoke(res.StatusCode, string(data), &invalidationBudget)
		if readErr != nil || !ok {
			return fmt.Errorf("post-revoke HTTP %d: %s (%v)", res.StatusCode, data, readErr)
		}
		if consumed {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		exact503s++
	}
	return nil
}

func proxy(listen, upstream string) error {
	target, err := url.Parse(upstream)
	if err != nil {
		return err
	}
	var listener net.Listener
	for deadline := time.Now().Add(20 * time.Second); ; {
		listener, err = net.Listen("tcp4", listen)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	event("bound", listen)
	p := httputil.NewSingleHostReverseProxy(target)
	return http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		event("received", map[string]string{
			"remote": r.RemoteAddr, "method": r.Method, "path": r.URL.RequestURI(),
		})
		p.ServeHTTP(w, r)
	}))
}

func main() {
	mode := flag.String("mode", "", "idle, stream, websocket, websocket-half-open, proxy, or control")
	cacheEnabled := flag.Bool("cache", false, "whether router endpoint caching is enabled")
	root := flag.String("root", "", "fiberd /proc/PID/root")
	base := flag.String("router", "", "router HTTP URL")
	namespace := flag.String("namespace", "", "Serving namespace")
	revision := flag.String("revision", "", "Serving revision")
	marker := flag.String("marker", "", "expected workload marker")
	listen := flag.String("listen", "", "proxy listen address")
	upstream := flag.String("upstream", "", "replacement real revision relay URL")
	address := flag.String("address", "", "control TCP address to probe")
	flag.Parse()
	var err error
	switch *mode {
	case "idle", "stream", "websocket", "websocket-half-open":
		err = connection(*root, *base, *namespace, *revision, *marker, *mode, *cacheEnabled)
	case "proxy":
		err = proxy(*listen, *upstream)
	case "control":
		var conn net.Conn
		conn, err = net.DialTimeout("tcp", *address, 2*time.Second)
		if err == nil {
			event("control-reachable", map[string]string{
				"local": conn.LocalAddr().String(), "remote": conn.RemoteAddr().String(),
			})
			err = conn.Close()
		}
	default:
		err = fmt.Errorf("invalid mode %q", *mode)
	}
	if err != nil {
		event("failed", err.Error())
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *mode == "websocket-half-open" {
		event("diagnostic-complete", *mode)
	} else {
		event("passed", *mode)
	}
}
