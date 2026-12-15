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
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database"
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

func TestReadyWaiter_CancelBeforeReady(t *testing.T) {
	w := newReadyWaiter()
	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- w.Wait(ctx)
	}()

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for readyWaiter.Wait to unblock on context cancel")
	}
}

func TestReadyWaiter_MultipleReadySignalsDoNotBlock(t *testing.T) {
	w := newReadyWaiter()

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			w.Signal()
		})
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("multiple concurrent Signal calls blocked")
	}

	// Additional signal after Wait must also not block or panic.
	if err := w.Wait(context.Background()); err != nil {
		t.Fatalf("expected nil from Wait after Signal, got %v", err)
	}
	w.Signal()
}

type fakeDiscordCloser struct {
	called   bool
	ctxErr   error
	deadline time.Time
	hasDead  bool
}

func (f *fakeDiscordCloser) Close(ctx context.Context) {
	f.called = true
	if ctx != nil {
		f.ctxErr = ctx.Err()
		f.deadline, f.hasDead = ctx.Deadline()
	}
}

func TestCloseDiscordClient_UsesFreshBoundedTimeoutContext(t *testing.T) {
	fake := &fakeDiscordCloser{}
	before := time.Now()
	closeDiscordClient(fake)

	if !fake.called {
		t.Fatal("expected Close to be called on discord client")
	}
	if fake.ctxErr != nil {
		t.Fatalf("expected uncanceled context for Close, got %v", fake.ctxErr)
	}
	if !fake.hasDead {
		t.Fatal("expected bounded deadline on Close context")
	}
	remaining := fake.deadline.Sub(before)
	if remaining <= 0 || remaining > discordCloseTimeout+time.Second {
		t.Fatalf("expected deadline within (0, %v], got %v", discordCloseTimeout+time.Second, remaining)
	}

	// Nil client must be safe.
	closeDiscordClient(nil)
}

func TestCloseGormDB_ClosesSQLPool(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("sqlDB failed: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		t.Fatalf("expected open DB before closeGormDB, got %v", err)
	}

	if err := closeGormDB(&database.DB{DB: gdb}); err != nil {
		t.Fatalf("closeGormDB returned unexpected error: %v", err)
	}
	if err := sqlDB.Ping(); err == nil {
		t.Fatal("expected sqlDB.Ping to fail after closeGormDB")
	}

	// Nil inputs must be safe.
	if err := closeGormDB(nil); err != nil {
		t.Fatalf("expected nil error for nil DB, got %v", err)
	}
	if err := closeGormDB(&database.DB{}); err != nil {
		t.Fatalf("expected nil error for empty DB wrapper, got %v", err)
	}
}
