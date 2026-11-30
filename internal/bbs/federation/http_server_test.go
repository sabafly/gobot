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

package federation_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sabafly/gobot/internal/bbs/federation"
)

func TestHTTPServer_SharedListenAddr(t *testing.T) {
	_, originStore, originSvc := openTestServiceDB(t, "2026-11-30", nil)
	_, listenerStore, _ := openTestServiceDB(t, "2026-11-30", nil)

	cipher, err := federation.NewTokenCipher([]byte("shared-listen-addr-test-secret"))
	if err != nil {
		t.Fatalf("NewTokenCipher: %v", err)
	}

	originSrv, err := federation.NewServer(federation.ServerDeps{
		Config: federation.ServerConfig{
			Enabled:   true,
			PublicURL: "https://origin.example.com",
			BasePath:  "/bbs",
			Peers: []federation.PeerConfig{{
				ID:    "peer-a",
				Name:  "Peer A",
				Token: "super-secret-peer-token-1234",
			}},
		},
		Service: originSvc,
		Hub:     federation.NewEventHub(16),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	_ = originStore

	cbSrv, err := federation.NewCallbackServer(federation.CallbackServerDeps{
		Config: federation.ClientConfig{
			Enabled:   true,
			PublicURL: "https://listener.example.com",
			BasePath:  "/bbs",
		},
		Store:  listenerStore,
		Cipher: cipher,
	})
	if err != nil {
		t.Fatalf("NewCallbackServer: %v", err)
	}

	// Empty listen_addr must fail.
	if _, err := federation.NewHTTPServer("   ", originSrv, cbSrv); err == nil {
		t.Fatal("expected error when listen_addr is empty")
	}

	// Neither component enabled must fail.
	if _, err := federation.NewHTTPServer("127.0.0.1:0", nil, nil); err == nil {
		t.Fatal("expected error when both server and callback are nil")
	}

	// Combined Server + CallbackServer sharing the same base_path and single HTTPServer.
	combined, err := federation.NewHTTPServer("127.0.0.1:0", originSrv, cbSrv)
	if err != nil {
		t.Fatalf("NewHTTPServer combined: %v", err)
	}

	// 1) Origin Server route (/bbs/api/v1/bbs/federation/capabilities) works.
	reqCap := httptest.NewRequest(http.MethodGet, "/bbs/api/v1/bbs/federation/capabilities", nil)
	reqCap.Header.Set("Authorization", "Bearer super-secret-peer-token-1234")
	recCap := httptest.NewRecorder()
	combined.Handler().ServeHTTP(recCap, reqCap)
	if recCap.Code != http.StatusOK {
		t.Fatalf("expected 200 on capabilities, got %d: %s", recCap.Code, recCap.Body.String())
	}
	if recCap.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected security header X-Content-Type-Options=nosniff")
	}

	// 2) Listener CallbackServer route (/bbs/api/v1/bbs/federation/client/callback) works on the same handler.
	reqCB := httptest.NewRequest(http.MethodGet, "/bbs/api/v1/bbs/federation/client/callback?error=access_denied", nil)
	recCB := httptest.NewRecorder()
	combined.Handler().ServeHTTP(recCB, reqCB)
	if recCB.Code != http.StatusBadRequest || !strings.Contains(recCB.Body.String(), "Invalid State") {
		t.Fatalf("expected 400 access_denied from callback route, got %d: %s", recCB.Code, recCB.Body.String())
	}
	if recCB.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("expected security header X-Frame-Options=DENY")
	}

	// 3) Server-only and Callback-only servers work independently.
	srvOnly, err := federation.NewHTTPServer("127.0.0.1:0", originSrv, nil)
	if err != nil {
		t.Fatalf("NewHTTPServer server-only: %v", err)
	}
	recOnly := httptest.NewRecorder()
	srvOnly.Handler().ServeHTTP(recOnly, httptest.NewRequest(http.MethodGet, "/bbs/api/v1/bbs/federation/client/callback", nil))
	if recOnly.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on callback route when only server is mounted, got %d", recOnly.Code)
	}

	cbOnly, err := federation.NewHTTPServer("127.0.0.1:0", nil, cbSrv)
	if err != nil {
		t.Fatalf("NewHTTPServer callback-only: %v", err)
	}
	recCBOnly := httptest.NewRecorder()
	cbOnly.Handler().ServeHTTP(recCBOnly, httptest.NewRequest(http.MethodGet, "/bbs/api/v1/bbs/federation/capabilities", nil))
	if recCBOnly.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on capabilities route when only callback is mounted, got %d", recCBOnly.Code)
	}

	// Invalid trusted_proxies on CallbackServer must fail closed.
	if _, err := federation.NewCallbackServer(federation.CallbackServerDeps{
		Config: federation.ClientConfig{
			Enabled:        true,
			PublicURL:      "https://listener.example.com",
			TrustedProxies: []string{"not-an-ip"},
		},
		Store:  listenerStore,
		Cipher: cipher,
	}); err == nil {
		t.Fatal("expected NewCallbackServer to reject invalid trusted_proxies entry")
	}

	// 4) Graceful ListenAndServe + cancel works cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := combined.ListenAndServe(ctx); err != nil {
		t.Fatalf("ListenAndServe returned unexpected error: %v", err)
	}
}
