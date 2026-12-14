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

package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

func openInternalFederationStore(tb testing.TB) *gormstore.Provider {
	tb.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		tb.Fatalf("open sqlite failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		tb.Fatalf("sql.DB failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	tb.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		tb.Fatalf("AutoMigrate failed: %v", err)
	}
	if err := gormstore.DropCrossProviderForeignKeys(db); err != nil {
		tb.Fatalf("DropCrossProviderForeignKeys failed: %v", err)
	}
	return gormstore.New(db)
}

func seedUserToken(
	tb testing.TB,
	store bbs.Store,
	cipher *TokenCipher,
	remoteKey string,
	userID snowflake.ID,
	accessPlain string,
	refreshPlain string,
	accessExp time.Time,
	policyVersion string,
) {
	tb.Helper()
	accEnc, err := cipher.Encrypt(accessPlain)
	if err != nil {
		tb.Fatalf("encrypt access failed: %v", err)
	}
	refEnc, err := cipher.Encrypt(refreshPlain)
	if err != nil {
		tb.Fatalf("encrypt refresh failed: %v", err)
	}
	tok := &bbs.FederationUserToken{
		RemoteKey:        remoteKey,
		UserID:           userID,
		AccessTokenEnc:   accEnc,
		AccessExpiresAt:  accessExp,
		RefreshTokenEnc:  refEnc,
		RefreshExpiresAt: time.Now().UTC().Add(24 * time.Hour),
		Scopes:           []string{bbs.FederationScopeWrite},
		PolicyVersion:    policyVersion,
	}
	if err := store.UpsertFederationUserToken(context.Background(), tok); err != nil {
		tb.Fatalf("UpsertFederationUserToken failed: %v", err)
	}
}

func TestRemoteProvider_EnsureCapabilities_Singleflight(t *testing.T) {
	var capCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/bbs/federation/capabilities" {
			capCalls.Add(1)
			time.Sleep(50 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				PolicyVersion:   "v1",
				AllowWrite:      true,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	prov, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     "origin",
			BaseURL: srv.URL,
			Token:   "peer-secret-token",
		},
		CallbackEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}

	const callers = 32
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			caps, err := prov.EnsureCapabilities(context.Background())
			if err != nil {
				t.Errorf("EnsureCapabilities failed: %v", err)
				return
			}
			if caps.PolicyVersion != "v1" || !caps.AllowWrite {
				t.Errorf("unexpected capabilities: %+v", caps)
			}
		}()
	}
	wg.Wait()

	if got := capCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to coalesce GetCapabilities to 1 RPC, got %d", got)
	}
}

func TestRemoteProvider_EnsureAccessTokenForScope_IndependentUsersAndCoalescing(t *testing.T) {
	store := openInternalFederationStore(t)
	cipher, err := NewTokenCipher([]byte("test-keyed-lock-passphrase-32b!!"))
	if err != nil {
		t.Fatalf("NewTokenCipher failed: %v", err)
	}

	const (
		remoteKey = "origin"
		numUsers  = 66
		baseUID   = snowflake.ID(200000)
	)
	slowUserID := baseUID
	slowRefreshTok := fmt.Sprintf("refresh-%d", slowUserID)
	collidingUserID := baseUID + 64
	collidingRefreshTok := fmt.Sprintf("refresh-%d", collidingUserID)

	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowOnce sync.Once
	var slowFinished atomic.Bool
	var slowRefreshCount atomic.Int32
	var collidingRefreshCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				PolicyVersion:   "v1",
				AllowWrite:      true,
			})
		case "/api/v1/bbs/federation/oauth/token":
			var req struct {
				RefreshToken string `json:"refresh_token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.RefreshToken {
			case slowRefreshTok:
				slowRefreshCount.Add(1)
				slowOnce.Do(func() { close(slowStarted) })
				<-releaseSlow
				slowFinished.Store(true)
			case collidingRefreshTok:
				collidingRefreshCount.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(TokenResponse{
				AccessToken:      "new-access-" + req.RefreshToken,
				ExpiresIn:        3600,
				RefreshToken:     "rotated-" + req.RefreshToken,
				RefreshExpiresIn: 86400,
				Scopes:           []string{bbs.FederationScopeWrite},
				PolicyVersion:    "v1",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prov, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     remoteKey,
			BaseURL: srv.URL,
			Token:   "peer-secret-token",
		},
		Store:           store,
		Cipher:          cipher,
		CallbackEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	prov.UpdateCapabilities(CapabilitiesResponse{
		ProtocolVersion: ProtocolVersion,
		PolicyVersion:   "v1",
		AllowWrite:      true,
	})

	now := time.Now().UTC()
	for i := range numUsers {
		uid := baseUID + snowflake.ID(i)
		exp := now.Add(-1 * time.Minute) // needs refresh
		if i >= 1 && i <= 32 {
			exp = now.Add(1 * time.Hour) // valid fast path
		}
		seedUserToken(t, store, cipher, remoteKey, uid, fmt.Sprintf("access-%d", uid), fmt.Sprintf("refresh-%d", uid), exp, "v1")
	}

	ctx := context.Background()
	var slowWG sync.WaitGroup
	// Launch 8 concurrent requests for the slow user to verify same-user deduplication.
	for range 8 {
		slowWG.Add(1)
		go func() {
			defer slowWG.Done()
			tok, _, err := prov.ensureAccessTokenForScope(ctx, slowUserID, false, bbs.FederationScopeWrite)
			if err != nil {
				t.Errorf("slow user ensureAccessTokenForScope failed: %v", err)
				return
			}
			if tok != "new-access-"+slowRefreshTok {
				t.Errorf("unexpected slow user token: %q", tok)
			}
		}()
	}

	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow user refresh to start")
	}

	var otherWG sync.WaitGroup
	for i := 1; i < numUsers; i++ {
		uid := baseUID + snowflake.ID(i)
		dups := 1
		if uid == collidingUserID {
			dups = 8
		}
		for range dups {
			otherWG.Add(1)
			go func(u snowflake.ID, idx int) {
				defer otherWG.Done()
				tok, _, err := prov.ensureAccessTokenForScope(ctx, u, false, bbs.FederationScopeWrite)
				if err != nil {
					t.Errorf("user %d ensureAccessTokenForScope failed: %v", u, err)
					return
				}
				if idx <= 32 && tok != fmt.Sprintf("access-%d", u) {
					t.Errorf("user %d expected cached token, got %q", u, tok)
				}
				if idx > 32 && !strings.HasPrefix(tok, "new-access-") {
					t.Errorf("user %d expected refreshed token, got %q", u, tok)
				}
			}(uid, i)
		}
	}
	otherWG.Wait()

	if slowFinished.Load() {
		close(releaseSlow)
		t.Fatal("unrelated users waited on the slow user refresh")
	}

	close(releaseSlow)
	slowWG.Wait()

	if got := slowRefreshCount.Load(); got != 1 {
		t.Fatalf("expected 1 RefreshToken RPC for slow user across 8 duplicate callers, got %d", got)
	}
	if got := collidingRefreshCount.Load(); got != 1 {
		t.Fatalf("expected 1 RefreshToken RPC for colliding user across 8 duplicate callers, got %d", got)
	}
	if got := prov.userTokenLocks.Len(); got != 0 {
		t.Fatalf("expected userTokenLocks.Len() == 0 after completion, got %d", got)
	}
}

func TestRemoteProvider_RevokeAndRefreshRace_NeverPersistsRevokedToken(t *testing.T) {
	store := openInternalFederationStore(t)
	cipher, err := NewTokenCipher([]byte("test-revoke-race-passphrase-32b!"))
	if err != nil {
		t.Fatalf("NewTokenCipher failed: %v", err)
	}

	const (
		remoteKey = "origin"
		userID    = snowflake.ID(555001)
	)

	// Subtest 1: Revoke enters first and blocks in RevokeUserGrant while Refresh waits on per-user lock.
	// When Revoke completes and deletes the token, Refresh must re-read the store, see ErrNotFound,
	// and never call RefreshToken or re-persist a revoked token.
	t.Run("revoke_first_blocks_refresh_from_persisting", func(t *testing.T) {
		revokeEntered := make(chan struct{})
		releaseRevoke := make(chan struct{})
		var refreshCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/bbs/federation/oauth/revoke":
				close(revokeEntered)
				<-releaseRevoke
				w.WriteHeader(http.StatusNoContent)
			case "/api/v1/bbs/federation/oauth/token":
				refreshCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(TokenResponse{
					AccessToken:      "should-not-persist",
					ExpiresIn:        3600,
					RefreshToken:     "should-not-persist-ref",
					RefreshExpiresIn: 86400,
					Scopes:           []string{bbs.FederationScopeWrite},
					PolicyVersion:    "v1",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		prov, err := NewRemoteProvider(RemoteProviderDeps{
			Config: RemoteConfig{
				Key:     remoteKey,
				BaseURL: srv.URL,
				Token:   "peer-secret-token",
			},
			Store:           store,
			Cipher:          cipher,
			CallbackEnabled: true,
		})
		if err != nil {
			t.Fatalf("NewRemoteProvider failed: %v", err)
		}
		prov.UpdateCapabilities(CapabilitiesResponse{
			ProtocolVersion: ProtocolVersion,
			PolicyVersion:   "v1",
			AllowWrite:      true,
		})
		seedUserToken(t, store, cipher, remoteKey, userID, "old-acc", "old-ref", time.Now().UTC().Add(-1*time.Minute), "v1")

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := prov.RevokeUserDelegation(context.Background(), userID); err != nil {
				t.Errorf("RevokeUserDelegation failed: %v", err)
			}
		}()

		<-revokeEntered
		var refreshErr error
		go func() {
			defer wg.Done()
			_, _, refreshErr = prov.ensureAccessTokenForScope(context.Background(), userID, false, bbs.FederationScopeWrite)
		}()

		// Give ensureAccessTokenForScope time to pass pre-lock read and block on userTokenLocks.Lock.
		time.Sleep(20 * time.Millisecond)
		close(releaseRevoke)
		wg.Wait()

		if !errors.Is(refreshErr, bbs.ErrFederationAuthRequired) {
			t.Fatalf("expected ErrFederationAuthRequired after revoke, got %v", refreshErr)
		}
		if got := refreshCalls.Load(); got != 0 {
			t.Fatalf("expected 0 RefreshToken RPCs after revoke, got %d", got)
		}
		if _, err := store.GetFederationUserToken(context.Background(), remoteKey, userID); !errors.Is(err, bbs.ErrNotFound) {
			t.Fatalf("expected revoked token to be absent from store, got err=%v", err)
		}
		if got := prov.userTokenLocks.Len(); got != 0 {
			t.Fatalf("expected userTokenLocks.Len() == 0, got %d", got)
		}
	})

	// Subtest 2: Concurrent stress race between Refresh and Revoke across repeated rounds.
	t.Run("concurrent_stress_never_leaves_revoked_token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/bbs/federation/oauth/revoke":
				time.Sleep(2 * time.Millisecond)
				w.WriteHeader(http.StatusNoContent)
			case "/api/v1/bbs/federation/oauth/token":
				time.Sleep(2 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(TokenResponse{
					AccessToken:      "refreshed-acc",
					ExpiresIn:        3600,
					RefreshToken:     "refreshed-ref",
					RefreshExpiresIn: 86400,
					Scopes:           []string{bbs.FederationScopeWrite},
					PolicyVersion:    "v1",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		prov, err := NewRemoteProvider(RemoteProviderDeps{
			Config: RemoteConfig{
				Key:     remoteKey,
				BaseURL: srv.URL,
				Token:   "peer-secret-token",
			},
			Store:           store,
			Cipher:          cipher,
			CallbackEnabled: true,
		})
		if err != nil {
			t.Fatalf("NewRemoteProvider failed: %v", err)
		}
		prov.UpdateCapabilities(CapabilitiesResponse{
			ProtocolVersion: ProtocolVersion,
			PolicyVersion:   "v1",
			AllowWrite:      true,
		})

		for round := range 20 {
			seedUserToken(t, store, cipher, remoteKey, userID, "stale-acc", "stale-ref", time.Now().UTC().Add(-1*time.Minute), "v1")

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				_, _, _ = prov.ensureAccessTokenForScope(context.Background(), userID, false, bbs.FederationScopeWrite)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, _, _ = prov.ensureAccessTokenForScope(context.Background(), userID, true, bbs.FederationScopeWrite)
			}()
			go func() {
				defer wg.Done()
				<-start
				if err := prov.RevokeUserDelegation(context.Background(), userID); err != nil {
					t.Errorf("round %d RevokeUserDelegation failed: %v", round, err)
				}
			}()
			close(start)
			wg.Wait()

			if _, err := store.GetFederationUserToken(context.Background(), remoteKey, userID); !errors.Is(err, bbs.ErrNotFound) {
				t.Fatalf("round %d: revoked token remained persisted in store (err=%v)", round, err)
			}
		}
		if got := prov.userTokenLocks.Len(); got != 0 {
			t.Fatalf("expected userTokenLocks.Len() == 0, got %d", got)
		}
	})
}

func BenchmarkEnsureAccessTokenForScope_IndependentUsers(b *testing.B) {
	store := openInternalFederationStore(b)
	cipher, err := NewTokenCipher([]byte("bench-keyed-lock-passphrase-32b!"))
	if err != nil {
		b.Fatalf("NewTokenCipher failed: %v", err)
	}

	const (
		remoteKey = "origin"
		numUsers  = 66
		baseUID   = snowflake.ID(300000)
	)
	slowUserID := baseUID
	slowRefreshPrefix := fmt.Sprintf("refresh-%d-", slowUserID)

	var (
		slowStarted      chan struct{}
		slowOnce         sync.Once
		slowFinished     atomic.Bool
		slowRefreshCount atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/bbs/federation/oauth/token" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			RefreshToken string `json:"refresh_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.HasPrefix(req.RefreshToken, slowRefreshPrefix) {
			slowRefreshCount.Add(1)
			slowOnce.Do(func() { close(slowStarted) })
			time.Sleep(100 * time.Millisecond)
			slowFinished.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TokenResponse{
			AccessToken:      "new-access-" + req.RefreshToken,
			ExpiresIn:        3600,
			RefreshToken:     "rotated-" + req.RefreshToken,
			RefreshExpiresIn: 86400,
			Scopes:           []string{bbs.FederationScopeWrite},
			PolicyVersion:    "v1",
		})
	}))
	defer srv.Close()

	prov, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     remoteKey,
			BaseURL: srv.URL,
			Token:   "peer-secret-token",
		},
		Store:           store,
		Cipher:          cipher,
		CallbackEnabled: true,
	})
	if err != nil {
		b.Fatalf("NewRemoteProvider failed: %v", err)
	}
	prov.UpdateCapabilities(CapabilitiesResponse{
		ProtocolVersion: ProtocolVersion,
		PolicyVersion:   "v1",
		AllowWrite:      true,
	})

	ctx := context.Background()
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		now := time.Now().UTC()
		for i := range numUsers {
			uid := baseUID + snowflake.ID(i)
			exp := now.Add(-1 * time.Minute)
			if i >= 1 && i <= 32 {
				exp = now.Add(1 * time.Hour)
			}
			seedUserToken(b, store, cipher, remoteKey, uid, fmt.Sprintf("access-%d-%d", uid, iter), fmt.Sprintf("refresh-%d-%d", uid, iter), exp, "v1")
		}
		slowStarted = make(chan struct{})
		slowOnce = sync.Once{}
		slowFinished.Store(false)
		slowRefreshCount.Store(0)
		b.StartTimer()

		var slowWG sync.WaitGroup
		for range 4 {
			slowWG.Add(1)
			go func() {
				defer slowWG.Done()
				if _, _, err := prov.ensureAccessTokenForScope(ctx, slowUserID, false, bbs.FederationScopeWrite); err != nil {
					b.Errorf("slow user refresh failed: %v", err)
				}
			}()
		}

		<-slowStarted

		var otherWG sync.WaitGroup
		for i := 1; i < numUsers; i++ {
			uid := baseUID + snowflake.ID(i)
			otherWG.Add(1)
			go func(u snowflake.ID) {
				defer otherWG.Done()
				if _, _, err := prov.ensureAccessTokenForScope(ctx, u, false, bbs.FederationScopeWrite); err != nil {
					b.Errorf("user %d ensureAccessTokenForScope failed: %v", u, err)
				}
			}(uid)
		}
		otherWG.Wait()

		if slowFinished.Load() {
			b.Fatal("unrelated users waited on the 100ms slow user refresh")
		}
		slowWG.Wait()

		if got := slowRefreshCount.Load(); got != 1 {
			b.Fatalf("expected 1 RefreshToken RPC for duplicate slow user callers, got %d", got)
		}
		if got := prov.userTokenLocks.Len(); got != 0 {
			b.Fatalf("expected userTokenLocks.Len() == 0, got %d", got)
		}
	}
}
