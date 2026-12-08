// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"testing"
)

func TestRelayOpenIncludesPeerInitiatedHalfClose(t *testing.T) {
	for _, state := range []string{"01", "0A", "08", "04", "05", "06", "09", "0B"} {
		rows := []string{fmt.Sprintf("0: 00000000:7530 00000000:0000 %s", state)}
		want := state == "01" || state == "0A" || state == "08"
		if got := relayOpen(rows); got != want {
			t.Errorf("TCP state %s: open=%v, want %v", state, got, want)
		}
	}
	if relayOpen(nil) {
		t.Fatal("absent relay reported open")
	}
}

func TestFrame(t *testing.T) {
	for _, tt := range []struct {
		name string
		wire []byte
		want string
		fail bool
	}{
		{"text", []byte{0x81, 2, 'o', 'k'}, "ok", false},
		{"extended", []byte{0x81, 126, 0, 2, 'o', 'k'}, "ok", false},
		{"truncated", []byte{0x81, 2, 'o'}, "", true},
		{"masked-server-frame", []byte{0x81, 0x80}, "", true},
		{"unbounded-size", []byte{0x81, 127}, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := frame(bufio.NewReader(bytes.NewReader(tt.wire)))
			if (err != nil) != tt.fail || (!tt.fail && string(got) != tt.want) {
				t.Fatalf("frame = %q, %v", got, err)
			}
		})
	}
	_, err := frame(bufio.NewReader(bytes.NewReader([]byte{0x88, 0})))
	if !errors.Is(err, errCloseFrame) {
		t.Fatalf("close frame = %v", err)
	}
}

func TestPayloadIdentity(t *testing.T) {
	data := []byte(`{"workload":"B","id":"original-payload"}`)
	if _, err := checkPayload(data, "A", "original-payload"); err == nil {
		t.Fatal("accepted the wrong workload")
	}
	if _, err := checkPayload(data, "B", "another-payload"); err == nil {
		t.Fatal("accepted the wrong request ID")
	}
	if _, err := checkPayload(data, "B", "original-payload"); err != nil {
		t.Fatal(err)
	}
}

func TestAcceptPostRevokeBoundsCachedInvalidationToSingleClosedRelayProbe(t *testing.T) {
	offBudget := 0
	if _, ok := acceptPostRevoke(502, "connection refused", &offBudget); ok {
		t.Fatal("cache-off mode must reject 502 connection refused")
	}
	if consumed, ok := acceptPostRevoke(503, noFiberBody, &offBudget); !ok || consumed {
		t.Fatalf("cache-off 503 = (%v, %v), want (false, true)", consumed, ok)
	}

	onBudget := 1
	if _, ok := acceptPostRevoke(502, "upstream call failed", &onBudget); ok {
		t.Fatal("must reject non-refused 502 body")
	}
	if consumed, ok := acceptPostRevoke(502, "connection refused\n", &onBudget); !ok || !consumed || onBudget != 0 {
		t.Fatalf("first cache-on 502 = (%v, %v) budget=%d, want (true, true) budget=0", consumed, ok, onBudget)
	}
	if _, ok := acceptPostRevoke(502, "connection refused", &onBudget); ok {
		t.Fatal("second 502 must be rejected after cached endpoint invalidation")
	}
	if consumed, ok := acceptPostRevoke(503, noFiberBody, &onBudget); !ok || consumed {
		t.Fatalf("subsequent 503 = (%v, %v), want (false, true)", consumed, ok)
	}
}
