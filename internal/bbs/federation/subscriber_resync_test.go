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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

func newSubscriberTestStore(tb testing.TB) *gormstore.Provider {
	tb.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		tb.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		tb.Fatalf("automigrate failed: %v", err)
	}
	return gormstore.New(db)
}

func TestSubscriber_ResyncRunsBeforeOpenEventsStream(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	boardID := uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var callOrder []string

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callOrder = append(callOrder, r.URL.Path)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/capabilities":
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-1",
				LatestSeq:       10,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+boardID.String():
			_ = json.NewEncoder(w).Encode(bbs.Board{
				ID:    boardID,
				Scope: bbs.ScopeGlobal,
				Name:  "Board A",
			})
		case strings.HasSuffix(r.URL.Path, "/threads"):
			_ = json.NewEncoder(w).Encode(ThreadListResponse{Threads: []bbs.Thread{}})
		case r.URL.Path == "/api/v1/bbs/federation/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-1\",\"latest_seq\":10}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			cancel()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     "prod",
			Label:   "Prod",
			BaseURL: fakeOrigin.URL,
			Token:   "tok",
		},
		Store: store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	mount := &bbs.BoardMount{
		BoardID:     boardID,
		ProviderKey: rp.Key(),
		GuildID:     snowflake.ID(1001),
		ChannelID:   snowflake.ID(2001),
		Active:      true,
	}
	if err := store.CreateBoardMount(context.Background(), mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}

	sub := NewSubscriber(rp, svc, nil)
	sub.connectOnce(ctx, nil)

	mu.Lock()
	order := append([]string(nil), callOrder...)
	mu.Unlock()

	boardIdx, eventsIdx := -1, -1
	for i, p := range order {
		if p == "/api/v1/bbs/federation/boards/"+boardID.String() && boardIdx == -1 {
			boardIdx = i
		}
		if p == "/api/v1/bbs/federation/events" && eventsIdx == -1 {
			eventsIdx = i
		}
	}
	if boardIdx == -1 || eventsIdx == -1 {
		t.Fatalf("expected both board resync and events stream calls, got order=%v", order)
	}
	if boardIdx > eventsIdx {
		t.Fatalf("expected resync GetBoard (idx=%d) to run BEFORE OpenEventsStream (idx=%d); order=%v", boardIdx, eventsIdx, order)
	}
}

func TestSubscriber_ResyncPreservesMountExcludedByAllowedBoardIDs(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	excludedBoardID := uuid.New()
	deletedBoardID := uuid.New()

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/bbs/federation/capabilities" {
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-1",
				LatestSeq:       1,
				PeerID:          "peer-a",
				AllowedBoardIDs: []uuid.UUID{deletedBoardID},
				PolicyVersion:   "2026-01-01",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeNotFound, Error: "not found"})
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     "prod",
			Label:   "Prod",
			BaseURL: fakeOrigin.URL,
			Token:   "tok",
		},
		Store: store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	ctx := context.Background()
	excludedMount := &bbs.BoardMount{
		BoardID:     excludedBoardID,
		ProviderKey: rp.Key(),
		GuildID:     snowflake.ID(1001),
		ChannelID:   snowflake.ID(2001),
		Active:      true,
	}
	if err := store.CreateBoardMount(ctx, excludedMount); err != nil {
		t.Fatalf("CreateBoardMount excluded failed: %v", err)
	}
	deletedMount := &bbs.BoardMount{
		BoardID:     deletedBoardID,
		ProviderKey: rp.Key(),
		GuildID:     snowflake.ID(1001),
		ChannelID:   snowflake.ID(2002),
		Active:      true,
	}
	if err := store.CreateBoardMount(ctx, deletedMount); err != nil {
		t.Fatalf("CreateBoardMount deleted failed: %v", err)
	}

	sub := NewSubscriber(rp, svc, nil)
	if err := sub.resyncMountedBoards(ctx, nil, []uuid.UUID{deletedBoardID}); err != nil {
		t.Fatalf("expected resyncMountedBoards to succeed for deleted allowed board, got %v", err)
	}

	gotExcluded, err := store.GetBoardMount(ctx, excludedMount.ID)
	if err != nil {
		t.Fatalf("GetBoardMount excluded failed: %v", err)
	}
	if !gotExcluded.Active {
		t.Fatal("expected mount excluded by allowed_board_ids to remain active")
	}

	gotDeleted, err := store.GetBoardMount(ctx, deletedMount.ID)
	if err != nil {
		t.Fatalf("GetBoardMount deleted failed: %v", err)
	}
	if gotDeleted.Active {
		t.Fatal("expected mount for actually deleted allowed board to be deactivated")
	}
}

func TestSubscriber_EpochChangeResetsLastSeq(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-new",
				LatestSeq:       3,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case "/api/v1/bbs/federation/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-new\",\"latest_seq\":3}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			cancel()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     "prod",
			Label:   "Prod",
			BaseURL: fakeOrigin.URL,
			Token:   "tok",
		},
		Store: store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	sub := NewSubscriber(rp, svc, nil)
	sub.mu.Lock()
	sub.lastEpoch = "epoch-old"
	sub.lastSeq = 500
	sub.needSync = false
	sub.mu.Unlock()

	sub.connectOnce(ctx, nil)

	sub.mu.Lock()
	gotEpoch := sub.lastEpoch
	gotSeq := sub.lastSeq
	gotNeedSync := sub.needSync
	sub.mu.Unlock()

	if gotEpoch != "epoch-new" {
		t.Fatalf("expected lastEpoch=epoch-new, got %q", gotEpoch)
	}
	if gotSeq != 3 {
		t.Fatalf("expected lastSeq to reset to 3 after epoch change, got %d", gotSeq)
	}
	if gotNeedSync {
		t.Fatal("expected needSync=false after resync")
	}
}

func TestSubscriber_ResyncEventClosesStreamWithBackoff(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-1",
				LatestSeq:       10,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case "/api/v1/bbs/federation/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: resync\ndata: {\"epoch\":\"epoch-1\",\"latest_seq\":50,\"reason\":\"overflow\"}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     "prod",
			Label:   "Prod",
			BaseURL: fakeOrigin.URL,
			Token:   "tok",
		},
		Store: store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	sub := NewSubscriber(rp, svc, nil)
	sub.mu.Lock()
	sub.lastEpoch = "epoch-1"
	sub.lastSeq = 10
	sub.needSync = false
	sub.mu.Unlock()

	connectedCleanly := sub.connectOnce(context.Background(), nil)
	if connectedCleanly {
		t.Fatal("expected connectOnce to return false on server resync event so reconnect backoff applies")
	}

	sub.mu.Lock()
	gotNeedSync := sub.needSync
	sub.mu.Unlock()
	if !gotNeedSync {
		t.Fatal("expected needSync=true after receiving server resync event")
	}
}

type faultyResyncStore struct {
	bbs.Store

	mu                  sync.Mutex
	listMountsErr       error
	deactivateMountErr  error
	listThreadMirrorErr error
}

func (s *faultyResyncStore) ListBoardMounts(ctx context.Context, filter bbs.BoardMountFilter) ([]bbs.BoardMount, error) {
	s.mu.Lock()
	err := s.listMountsErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Store.ListBoardMounts(ctx, filter)
}

func (s *faultyResyncStore) DeactivateBoardMount(ctx context.Context, id uuid.UUID) error {
	s.mu.Lock()
	err := s.deactivateMountErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.DeactivateBoardMount(ctx, id)
}

func (s *faultyResyncStore) ListThreadMirrorsByMount(ctx context.Context, mountID uuid.UUID) ([]bbs.ThreadMirror, error) {
	s.mu.Lock()
	err := s.listThreadMirrorErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Store.ListThreadMirrorsByMount(ctx, mountID)
}

func TestClient_ListPostsAfterRes_MapsAPIErrors(t *testing.T) {
	notFoundCodeThreadID := uuid.New()
	notFoundHTTPThreadID := uuid.New()
	unavailableThreadID := uuid.New()

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, notFoundCodeThreadID.String()):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeNotFound, Error: "thread not found"})
		case strings.Contains(r.URL.Path, notFoundHTTPThreadID.String()):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("404 page not found"))
		case strings.Contains(r.URL.Path, unavailableThreadID.String()):
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeUnavailable, Error: "backend down"})
		default:
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(PostListResponse{Posts: []bbs.Post{}})
		}
	}))
	defer fakeOrigin.Close()

	client := NewClient(RemoteConfig{
		Key:     "prod",
		BaseURL: fakeOrigin.URL,
		Token:   "tok",
	})

	if _, err := client.ListPostsAfterRes(context.Background(), notFoundCodeThreadID, 0); !errors.Is(err, bbs.ErrNotFound) {
		t.Fatalf("expected bbs.ErrNotFound for CodeNotFound, got %v", err)
	}
	if _, err := client.ListPostsAfterRes(context.Background(), notFoundHTTPThreadID, 0); !errors.Is(err, bbs.ErrNotFound) {
		t.Fatalf("expected bbs.ErrNotFound for bare HTTP 404, got %v", err)
	}
	if _, err := client.ListPostsAfterRes(context.Background(), unavailableThreadID, 0); !errors.Is(err, bbs.ErrFederationUnavailable) {
		t.Fatalf("expected bbs.ErrFederationUnavailable for HTTP 503, got %v", err)
	}
}

func TestSubscriber_ResyncListBoardMountsFailureRetainsCursorAndRetries(t *testing.T) {
	baseStore := newSubscriberTestStore(t)
	faultStore := &faultyResyncStore{
		Store:         baseStore,
		listMountsErr: errors.New("temporary db outage"),
	}
	reg := bbs.NewProviderRegistry(baseStore.Key())
	reg.Register(baseStore)
	svc := bbs.NewService(reg, faultStore, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	var eventsCalls atomic.Int32
	var cancelSSE context.CancelFunc

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-2",
				LatestSeq:       42,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case "/api/v1/bbs/federation/events":
			eventsCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-2\",\"latest_seq\":42}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if cancelSSE != nil {
				cancelSSE()
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"},
		Store:  faultStore,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	sub := NewSubscriber(rp, svc, nil)
	sub.mu.Lock()
	sub.lastEpoch = "epoch-1"
	sub.lastSeq = 10
	sub.needSync = true
	sub.mu.Unlock()

	if ok := sub.connectOnce(context.Background(), nil); ok {
		t.Fatal("expected connectOnce to return false when ListBoardMounts fails")
	}
	if got := eventsCalls.Load(); got != 0 {
		t.Fatalf("expected OpenEventsStream not to be called on failed resync, got %d calls", got)
	}
	sub.mu.Lock()
	if sub.lastEpoch != "epoch-1" || sub.lastSeq != 10 || !sub.needSync {
		t.Fatalf("expected cursor/needSync unchanged after failure, got epoch=%q seq=%d needSync=%v",
			sub.lastEpoch, sub.lastSeq, sub.needSync)
	}
	sub.mu.Unlock()

	// Clear store failure and retry.
	faultStore.mu.Lock()
	faultStore.listMountsErr = nil
	faultStore.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelSSE = cancel

	sub.connectOnce(ctx, nil)
	if got := eventsCalls.Load(); got != 1 {
		t.Fatalf("expected OpenEventsStream to be called once on retry, got %d", got)
	}
	sub.mu.Lock()
	if sub.lastEpoch != "epoch-2" || sub.lastSeq != 42 || sub.needSync {
		t.Fatalf("expected cursor committed and needSync=false on retry, got epoch=%q seq=%d needSync=%v",
			sub.lastEpoch, sub.lastSeq, sub.needSync)
	}
	sub.mu.Unlock()
}

func TestSubscriber_ResyncTransientErrorsRetainCursorAndRetry(t *testing.T) {
	cases := []struct {
		name string
		mode string
	}{
		{name: "GetBoard_500", mode: "get_board_500"},
		{name: "GetBoard_timeout", mode: "get_board_timeout"},
		{name: "ListThreads_503", mode: "list_threads_503"},
		{name: "ListThreadMirrorsByMount_store_err", mode: "list_mirrors_err"},
		{name: "GetThread_500", mode: "get_thread_500"},
		{name: "ListPostsAfterRes_mirrored_503", mode: "list_posts_mirrored_503"},
		{name: "ListPostsAfterRes_new_thread_503", mode: "list_posts_new_503"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseStore := newSubscriberTestStore(t)
			faultStore := &faultyResyncStore{Store: baseStore}
			reg := bbs.NewProviderRegistry(baseStore.Key())
			reg.Register(baseStore)
			svc := bbs.NewService(reg, faultStore, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

			boardID := uuid.New()
			mirroredThreadID := uuid.New()
			newThreadID := uuid.New()
			now := time.Now().UTC()

			var (
				failActive  atomic.Bool
				eventsCalls atomic.Int32
				cancelSSE   context.CancelFunc
			)
			failActive.Store(true)
			if tc.mode == "list_mirrors_err" {
				faultStore.listThreadMirrorErr = errors.New("db mirror read failed")
			}

			fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Path
				switch {
				case path == "/api/v1/bbs/federation/capabilities":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
						ProtocolVersion: ProtocolVersion,
						InstanceEpoch:   "epoch-2",
						LatestSeq:       99,
						PeerID:          "peer-a",
						PolicyVersion:   "2026-01-01",
					})
				case path == "/api/v1/bbs/federation/boards/"+boardID.String():
					if failActive.Load() {
						if tc.mode == "get_board_500" {
							w.WriteHeader(http.StatusInternalServerError)
							_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeUnavailable, Error: "origin error"})
							return
						}
						if tc.mode == "get_board_timeout" {
							select {
							case <-time.After(300 * time.Millisecond):
							case <-r.Context().Done():
							}
							return
						}
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(bbs.Board{ID: boardID, Scope: bbs.ScopeGlobal, Name: "Board A"})
				case path == "/api/v1/bbs/federation/boards/"+boardID.String()+"/threads":
					if failActive.Load() && tc.mode == "list_threads_503" {
						w.WriteHeader(http.StatusServiceUnavailable)
						_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeUnavailable, Error: "threads unavailable"})
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(ThreadListResponse{
						Threads: []bbs.Thread{
							{ID: newThreadID, BoardID: boardID, Title: "New", Status: bbs.ThreadStatusActive, CreatedAt: now.Add(time.Minute)},
						},
					})
				case path == "/api/v1/bbs/federation/threads/"+mirroredThreadID.String():
					if failActive.Load() && tc.mode == "get_thread_500" {
						w.WriteHeader(http.StatusInternalServerError)
						_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeUnavailable, Error: "thread lookup failed"})
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(bbs.Thread{ID: mirroredThreadID, BoardID: boardID, Title: "Mirrored", Status: bbs.ThreadStatusActive})
				case path == "/api/v1/bbs/federation/threads/"+mirroredThreadID.String()+"/posts":
					if failActive.Load() && tc.mode == "list_posts_mirrored_503" {
						w.WriteHeader(http.StatusServiceUnavailable)
						_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeUnavailable, Error: "posts unavailable"})
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(PostListResponse{Posts: []bbs.Post{{ID: uuid.New(), ResNumber: 2, Body: "reply"}}})
				case path == "/api/v1/bbs/federation/threads/"+newThreadID.String()+"/posts":
					if failActive.Load() && tc.mode == "list_posts_new_503" {
						w.WriteHeader(http.StatusServiceUnavailable)
						_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeUnavailable, Error: "new thread posts unavailable"})
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(PostListResponse{Posts: []bbs.Post{{ID: uuid.New(), ResNumber: 1, Body: "op"}}})
				case path == "/api/v1/bbs/federation/events":
					eventsCalls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-2\",\"latest_seq\":99}\n\n"))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					if cancelSSE != nil {
						cancelSSE()
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer fakeOrigin.Close()

			cfg := RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"}
			if tc.mode == "get_board_timeout" {
				cfg.Timeout = 80 * time.Millisecond
			}
			rp, err := NewRemoteProvider(RemoteProviderDeps{
				Config: cfg,
				Store:  faultStore,
			})
			if err != nil {
				t.Fatalf("NewRemoteProvider failed: %v", err)
			}
			reg.Register(rp)

			mount := &bbs.BoardMount{
				BoardID:     boardID,
				ProviderKey: rp.Key(),
				GuildID:     snowflake.ID(1001),
				ChannelID:   snowflake.ID(2001),
				Active:      true,
				CreatedAt:   now,
			}
			if err := baseStore.CreateBoardMount(context.Background(), mount); err != nil {
				t.Fatalf("CreateBoardMount failed: %v", err)
			}
			if err := baseStore.CreateThreadMirror(context.Background(), &bbs.ThreadMirror{
				BoardMountID:    mount.ID,
				ThreadID:        mirroredThreadID,
				DiscordThreadID: snowflake.ID(3001),
				SyncedUpToRes:   1,
			}); err != nil {
				t.Fatalf("CreateThreadMirror failed: %v", err)
			}

			sub := NewSubscriber(rp, svc, nil)
			sub.mu.Lock()
			sub.lastEpoch = "epoch-1"
			sub.lastSeq = 10
			sub.needSync = true
			sub.mu.Unlock()

			// First attempt: transient error must fail connectOnce without advancing cursor or opening SSE.
			if ok := sub.connectOnce(context.Background(), nil); ok {
				t.Fatalf("expected connectOnce to return false on %s", tc.name)
			}
			if got := eventsCalls.Load(); got != 0 {
				t.Fatalf("expected 0 OpenEventsStream calls after transient failure, got %d", got)
			}
			sub.mu.Lock()
			if sub.lastEpoch != "epoch-1" || sub.lastSeq != 10 || !sub.needSync {
				t.Fatalf("expected cursor/needSync unchanged after %s, got epoch=%q seq=%d needSync=%v",
					tc.name, sub.lastEpoch, sub.lastSeq, sub.needSync)
			}
			sub.mu.Unlock()

			// Clear fault and retry: resync succeeds, commits cursor, clears needSync, and opens SSE.
			failActive.Store(false)
			faultStore.mu.Lock()
			faultStore.listThreadMirrorErr = nil
			faultStore.mu.Unlock()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cancelSSE = cancel

			sub.connectOnce(ctx, nil)
			if got := eventsCalls.Load(); got != 1 {
				t.Fatalf("expected OpenEventsStream called once on retry, got %d", got)
			}
			sub.mu.Lock()
			if sub.lastEpoch != "epoch-2" || sub.lastSeq != 99 || sub.needSync {
				t.Fatalf("expected cursor committed and needSync=false on retry, got epoch=%q seq=%d needSync=%v",
					sub.lastEpoch, sub.lastSeq, sub.needSync)
			}
			sub.mu.Unlock()
		})
	}
}

func TestSubscriber_ResyncDeletedBoardDeactivateFailureIsTransient(t *testing.T) {
	baseStore := newSubscriberTestStore(t)
	faultStore := &faultyResyncStore{
		Store:              baseStore,
		deactivateMountErr: errors.New("db write error"),
	}
	reg := bbs.NewProviderRegistry(baseStore.Key())
	reg.Register(baseStore)
	svc := bbs.NewService(reg, faultStore, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	deletedBoardID := uuid.New()
	var (
		eventsCalls atomic.Int32
		cancelSSE   context.CancelFunc
	)

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-2",
				LatestSeq:       20,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case "/api/v1/bbs/federation/events":
			eventsCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-2\",\"latest_seq\":20}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if cancelSSE != nil {
				cancelSSE()
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeNotFound, Error: "board deleted"})
		}
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"},
		Store:  faultStore,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	mount := &bbs.BoardMount{
		BoardID:     deletedBoardID,
		ProviderKey: rp.Key(),
		GuildID:     snowflake.ID(1001),
		ChannelID:   snowflake.ID(2001),
		Active:      true,
	}
	if err := baseStore.CreateBoardMount(context.Background(), mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}

	sub := NewSubscriber(rp, svc, nil)
	sub.mu.Lock()
	sub.lastEpoch = "epoch-1"
	sub.lastSeq = 5
	sub.needSync = true
	sub.mu.Unlock()

	// DeactivateBoardMount fails -> treated as transient error.
	if ok := sub.connectOnce(context.Background(), nil); ok {
		t.Fatal("expected connectOnce to return false when DeactivateBoardMount fails")
	}
	if got := eventsCalls.Load(); got != 0 {
		t.Fatalf("expected 0 OpenEventsStream calls, got %d", got)
	}
	sub.mu.Lock()
	if sub.lastEpoch != "epoch-1" || sub.lastSeq != 5 || !sub.needSync {
		t.Fatalf("expected cursor unchanged after deactivate failure, got epoch=%q seq=%d needSync=%v",
			sub.lastEpoch, sub.lastSeq, sub.needSync)
	}
	sub.mu.Unlock()

	// Clear store error -> mount is deactivated, resync succeeds, cursor advances.
	faultStore.mu.Lock()
	faultStore.deactivateMountErr = nil
	faultStore.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelSSE = cancel

	sub.connectOnce(ctx, nil)
	if got := eventsCalls.Load(); got != 1 {
		t.Fatalf("expected 1 OpenEventsStream call on retry, got %d", got)
	}
	gotMount, err := baseStore.GetBoardMount(context.Background(), mount.ID)
	if err != nil {
		t.Fatalf("GetBoardMount failed: %v", err)
	}
	if gotMount.Active {
		t.Fatal("expected deleted board mount to be deactivated on retry")
	}
	sub.mu.Lock()
	if sub.lastEpoch != "epoch-2" || sub.lastSeq != 20 || sub.needSync {
		t.Fatalf("expected cursor committed on retry, got epoch=%q seq=%d needSync=%v",
			sub.lastEpoch, sub.lastSeq, sub.needSync)
	}
	sub.mu.Unlock()
}

func TestSubscriber_ResyncPermanentNotFoundThreadAndPostsSkipped(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	boardID := uuid.New()
	missingThreadID := uuid.New()
	missingPostsThreadID := uuid.New()
	missingNewThreadID := uuid.New()
	now := time.Now().UTC()

	var eventsCalls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-1",
				LatestSeq:       33,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case path == "/api/v1/bbs/federation/boards/"+boardID.String():
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(bbs.Board{ID: boardID, Scope: bbs.ScopeGlobal, Name: "Board A"})
		case path == "/api/v1/bbs/federation/boards/"+boardID.String()+"/threads":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ThreadListResponse{
				Threads: []bbs.Thread{
					{ID: missingNewThreadID, BoardID: boardID, Title: "Deleted New", Status: bbs.ThreadStatusActive, CreatedAt: now.Add(time.Minute)},
				},
			})
		case path == "/api/v1/bbs/federation/threads/"+missingThreadID.String():
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeNotFound, Error: "thread deleted"})
		case path == "/api/v1/bbs/federation/threads/"+missingPostsThreadID.String():
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(bbs.Thread{ID: missingPostsThreadID, BoardID: boardID, Title: "Posts Deleted", Status: bbs.ThreadStatusActive})
		case path == "/api/v1/bbs/federation/threads/"+missingPostsThreadID.String()+"/posts":
			// Bare HTTP 404 without JSON error body.
			w.WriteHeader(http.StatusNotFound)
		case path == "/api/v1/bbs/federation/threads/"+missingNewThreadID.String()+"/posts":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeNotFound, Error: "new thread deleted"})
		case path == "/api/v1/bbs/federation/events":
			eventsCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-1\",\"latest_seq\":33}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			cancel()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"},
		Store:  store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	mount := &bbs.BoardMount{
		BoardID:     boardID,
		ProviderKey: rp.Key(),
		GuildID:     snowflake.ID(1001),
		ChannelID:   snowflake.ID(2001),
		Active:      true,
		CreatedAt:   now,
	}
	if err := store.CreateBoardMount(context.Background(), mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}
	for i, tid := range []uuid.UUID{missingThreadID, missingPostsThreadID} {
		if err := store.CreateThreadMirror(context.Background(), &bbs.ThreadMirror{
			BoardMountID:    mount.ID,
			ThreadID:        tid,
			DiscordThreadID: snowflake.ID(3001 + i),
			SyncedUpToRes:   1,
		}); err != nil {
			t.Fatalf("CreateThreadMirror failed: %v", err)
		}
	}

	sub := NewSubscriber(rp, svc, nil)
	sub.connectOnce(ctx, nil)

	if got := eventsCalls.Load(); got != 1 {
		t.Fatalf("expected OpenEventsStream to be called once when only 404 threads were encountered, got %d", got)
	}
	sub.mu.Lock()
	if sub.lastEpoch != "epoch-1" || sub.lastSeq != 33 || sub.needSync {
		t.Fatalf("expected cursor committed and needSync=false, got epoch=%q seq=%d needSync=%v",
			sub.lastEpoch, sub.lastSeq, sub.needSync)
	}
	sub.mu.Unlock()
}

func TestSubscriber_ResyncAggregatesMultipleTransientErrors(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	boardA := uuid.New()
	boardB := uuid.New()

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(ErrorResponse{Code: CodeUnavailable, Error: "origin error"})
	}))
	defer fakeOrigin.Close()

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"},
		Store:  store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	for i, bID := range []uuid.UUID{boardA, boardB} {
		if err := store.CreateBoardMount(context.Background(), &bbs.BoardMount{
			BoardID:     bID,
			ProviderKey: rp.Key(),
			GuildID:     snowflake.ID(1001),
			ChannelID:   snowflake.ID(2001 + i),
			Active:      true,
		}); err != nil {
			t.Fatalf("CreateBoardMount failed: %v", err)
		}
	}

	sub := NewSubscriber(rp, svc, nil)
	err = sub.resyncMountedBoards(context.Background(), nil, nil)
	if err == nil {
		t.Fatal("expected aggregated error when multiple boards fail with 500")
	}
	if !errors.Is(err, bbs.ErrFederationUnavailable) {
		t.Fatalf("expected error to wrap bbs.ErrFederationUnavailable, got %v", err)
	}
	if !strings.Contains(err.Error(), boardA.String()) || !strings.Contains(err.Error(), boardB.String()) {
		t.Fatalf("expected aggregated error to mention both failed boards (%s and %s), got %v", boardA, boardB, err)
	}
}
