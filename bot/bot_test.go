/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package bot

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPprofFlagDefaults(t *testing.T) {
	pprofFlag := Command().Flags().Lookup("pprof")
	if pprofFlag == nil {
		t.Fatal("expected --pprof flag to be registered")
	}
	if pprofFlag.DefValue != "false" {
		t.Fatalf("expected --pprof default to be false, got %q", pprofFlag.DefValue)
	}

	addrFlag := Command().Flags().Lookup("pprof-addr")
	if addrFlag == nil {
		t.Fatal("expected --pprof-addr flag to be registered")
	}
	if addrFlag.DefValue != "127.0.0.1:6060" {
		t.Fatalf("expected --pprof-addr default to be 127.0.0.1:6060, got %q", addrFlag.DefValue)
	}
}

func TestNewPprofServer_IsolatedMuxAndTimeout(t *testing.T) {
	srv := newPprofServer("")
	if srv.Addr != defaultPprofAddr {
		t.Fatalf("expected empty addr to default to %q, got %q", defaultPprofAddr, srv.Addr)
	}
	if srv.ReadHeaderTimeout <= 0 {
		t.Fatalf("expected positive ReadHeaderTimeout, got %v", srv.ReadHeaderTimeout)
	}
	if srv.Handler == nil {
		t.Fatal("expected non-nil Handler")
	}
	mux, ok := srv.Handler.(*http.ServeMux)
	if !ok {
		t.Fatalf("expected *http.ServeMux handler, got %T", srv.Handler)
	}
	if mux == http.DefaultServeMux {
		t.Fatal("expected isolated *http.ServeMux, not http.DefaultServeMux")
	}

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/cmdline", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 from /debug/pprof/cmdline, got %d", rec.Code)
	}

	notFoundReq := httptest.NewRequest(http.MethodGet, "/not-pprof", nil)
	notFoundRec := httptest.NewRecorder()
	mux.ServeHTTP(notFoundRec, notFoundReq)
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("expected HTTP 404 for non-pprof path, got %d", notFoundRec.Code)
	}
}

func TestServePprof_GracefulShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve free loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srv := newPprofServer(addr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- servePprof(ctx, srv)
	}()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	var lastErr error
	ready := false
	for range 20 {
		resp, err := client.Get("http://" + addr + "/debug/pprof/cmdline")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		} else {
			lastErr = err
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("pprof server did not become ready on %s: %v", addr, lastErr)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("servePprof returned unexpected error on shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for servePprof to shut down")
	}

	// Verify the port was released cleanly.
	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("expected port %s to be released after shutdown, got: %v", addr, err)
	}
	_ = ln2.Close()
}
