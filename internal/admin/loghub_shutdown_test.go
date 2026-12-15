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

package admin_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/internal/admin"
)

func TestLogHub_CloseClosesSubscribersAndAllowsLateAppend(t *testing.T) {
	hub := admin.NewLogHub(16)
	var outBuf bytes.Buffer
	logger := slog.New(admin.NewTeeHandler(slog.NewTextHandler(&outBuf, &slog.HandlerOptions{Level: slog.LevelInfo}), hub))

	sub1, unsub1 := hub.Subscribe(4)
	sub2, unsub2 := hub.Subscribe(4)

	hub.Close()
	// Idempotent second close must not panic.
	hub.Close()

	// Active subscriber channels must be closed immediately.
	if _, open := <-sub1; open {
		t.Fatal("expected sub1 channel to be closed after LogHub.Close")
	}
	if _, open := <-sub2; open {
		t.Fatal("expected sub2 channel to be closed after LogHub.Close")
	}

	// Unsubscribing after Close must not panic.
	unsub1()
	unsub2()

	// Late subscribers must receive an already-closed channel.
	lateCh, lateUnsub := hub.Subscribe(4)
	if _, open := <-lateCh; open {
		t.Fatal("expected late subscriber channel to be closed")
	}
	lateUnsub()

	// Subsequent Append and slog calls must not panic on closed channels.
	hub.Append(admin.LogEntry{Level: "INFO", Message: "after close direct"})
	logger.Info("after close slog")
	if !strings.Contains(outBuf.String(), "after close slog") {
		t.Fatalf("expected downstream slog output after LogHub.Close, got %q", outBuf.String())
	}

	// Nil receiver must be safe.
	var nilHub *admin.LogHub
	nilHub.Close()
	nilCh, nilUnsub := nilHub.Subscribe(4)
	if _, open := <-nilCh; open {
		t.Fatal("expected nil LogHub subscriber channel to be closed")
	}
	nilUnsub()
}

func TestHandleLogsStream_ExitsOnLogHubClose(t *testing.T) {
	db := newTestAdminDB(t)
	logHub := admin.NewLogHub(64)

	srv, err := admin.NewServer(admin.ServerDeps{
		Config: components.Config{LocaleDir: "../../locales"},
		AdminConfig: components.ConfigAdmin{
			Enabled:   true,
			PublicURL: "http://127.0.0.1:8080",
			OAuth:     components.ConfigAdminOAuth{ClientID: "999000", ClientSecret: "sec"},
			Users:     []components.ConfigAdminUser{{UserID: snowflake.ID(1001), Role: admin.RoleSuperAdmin}},
		},
		DB:     db,
		LogHub: logHub,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	tok, _, err := admin.NewSessionStore(db.DB).Create(
		context.Background(),
		snowflake.ID(1001),
		"superop",
		"Super Op",
		admin.RoleSuperAdmin,
		"test-sse",
		time.Hour,
	)
	if err != nil {
		t.Fatalf("Create session failed: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/api/v1/logs/stream", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/logs/stream failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}

	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading initial SSE heartbeat: %v", err)
	}
	if !strings.Contains(line, ": connected") {
		t.Fatalf("expected initial heartbeat ': connected', got %q", line)
	}

	logHub.Close()

	eofCh := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, br)
		eofCh <- readErr
	}()

	select {
	case readErr := <-eofCh:
		if readErr != nil {
			t.Fatalf("expected clean EOF after LogHub.Close, got %v", readErr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for handleLogsStream to return after LogHub.Close")
	}
}

func TestServer_ListenAndServe_TerminatesActiveSSEOnCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve free loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	db := newTestAdminDB(t)
	logHub := admin.NewLogHub(64)

	srv, err := admin.NewServer(admin.ServerDeps{
		Config: components.Config{LocaleDir: "../../locales"},
		AdminConfig: components.ConfigAdmin{
			Enabled:    true,
			ListenAddr: addr,
			PublicURL:  "http://" + addr,
			OAuth:      components.ConfigAdminOAuth{ClientID: "999000", ClientSecret: "sec"},
			Users:      []components.ConfigAdminUser{{UserID: snowflake.ID(1001), Role: admin.RoleSuperAdmin}},
		},
		DB:     db,
		LogHub: logHub,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	tok, _, err := admin.NewSessionStore(db.DB).Create(
		context.Background(),
		snowflake.ID(1001),
		"superop",
		"Super Op",
		admin.RoleSuperAdmin,
		"test-sse-shutdown",
		time.Hour,
	)
	if err != nil {
		t.Fatalf("Create session failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ListenAndServe(ctx)
	}()

	client := &http.Client{}
	var resp *http.Response
	var lastErr error
	for range 40 {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/api/v1/logs/stream", nil)
		if reqErr != nil {
			t.Fatalf("NewRequest failed: %v", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		r, doErr := client.Do(req)
		if doErr == nil {
			resp = r
			break
		}
		lastErr = doErr
		time.Sleep(25 * time.Millisecond)
	}
	if resp == nil {
		t.Fatalf("failed to connect to admin SSE server on %s: %v", addr, lastErr)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from /api/v1/logs/stream, got %d", resp.StatusCode)
	}

	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading initial SSE heartbeat: %v", err)
	}
	if !strings.Contains(line, ": connected") {
		t.Fatalf("expected initial heartbeat ': connected', got %q", line)
	}

	eofCh := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, br)
		eofCh <- readErr
	}()

	start := time.Now()
	cancel()

	select {
	case serveErr := <-serveDone:
		if serveErr != nil {
			t.Fatalf("ListenAndServe returned unexpected error: %v", serveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ListenAndServe did not shut down promptly with active SSE client")
	}

	elapsed := time.Since(start)
	if elapsed >= 2*time.Second {
		t.Fatalf("expected shutdown well under 5s timeout, took %v", elapsed)
	}

	select {
	case readErr := <-eofCh:
		if readErr != nil {
			t.Fatalf("SSE client read returned unexpected error: %v", readErr)
		}
	case <-time.After(time.Second):
		t.Fatal("SSE client did not receive stream termination after server shutdown")
	}
}
