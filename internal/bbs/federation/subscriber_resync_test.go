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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/discordsync"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
	"github.com/sabafly/gobot/internal/i18n"
)

func newSubscriberTestStore(tb testing.TB) *gormstore.Provider {
	tb.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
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
		tb.Fatalf("automigrate failed: %v", err)
	}
	return gormstore.New(db)
}

type subscriberRoundTripFunc func(*http.Request) (*http.Response, error)

func (f subscriberRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func subscriberJSONResponse(status int, body any) *http.Response {
	raw, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

func newSubscriberMockDiscordClient(t *testing.T, rt subscriberRoundTripFunc) *bot.Client {
	t.Helper()
	httpClient := &http.Client{Transport: rt}
	return &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(httpClient))),
		Caches:        cache.New(),
	}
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
	sub.resyncMountedBoards(ctx, nil, []uuid.UUID{deletedBoardID})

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

func TestSubscriber_ResyncReconcilesAbonedPosts_FilteredOrigin(t *testing.T) {
	if err := i18n.LoadLocales("../../../locales"); err != nil {
		t.Fatalf("load locales failed: %v", err)
	}
	ctx := context.Background()

	// Origin setup with real federation.Server supporting ?abone=true&up_to_res=...
	originStore := newSubscriberTestStore(t)
	originReg := bbs.NewProviderRegistry(originStore.Key())
	originReg.Register(originStore)
	originSvc := bbs.NewService(originReg, originStore, bbs.NewIdentityGenerator([]byte("origin-secret-key-32-bytes-long!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	cat, err := originStore.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope: bbs.ScopeGlobal,
		Slug:  "news",
		Name:  "News",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := originStore.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeGlobal,
		Slug:       "general",
		Name:       "General",
		Rules:      bbs.BoardRules{MaxRes: 100}.Normalize(),
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}
	thread, post1, err := originStore.CreateThread(ctx, bbs.CreateThreadRecord{
		BoardID: board.ID,
		Title:   "Resync Abone Thread",
		Rules:   board.Rules,
		FirstPost: bbs.CreatePostRecord{
			Name: "OP",
			Body: "first post body",
		},
	})
	if err != nil {
		t.Fatalf("CreateThread failed: %v", err)
	}
	post2, _, err := originStore.CreatePost(ctx, bbs.CreatePostRecord{
		ThreadID: thread.ID,
		Name:     "User2",
		Body:     "rule breaking post",
	})
	if err != nil {
		t.Fatalf("CreatePost 2 failed: %v", err)
	}
	post3, _, err := originStore.CreatePost(ctx, bbs.CreatePostRecord{
		ThreadID: thread.ID,
		Name:     "User3",
		Body:     "normal third post",
	})
	if err != nil {
		t.Fatalf("CreatePost 3 failed: %v", err)
	}

	// Abone post #2 while listener is disconnected.
	if _, err := originStore.AbonePost(ctx, post2.ID, "moderator redaction"); err != nil {
		t.Fatalf("AbonePost failed: %v", err)
	}

	hub := NewEventHub(64)
	srv, err := NewServer(ServerDeps{
		Config: ServerConfig{
			Enabled:   true,
			PublicURL: "https://origin.example.com",
			Peers: []PeerConfig{
				{ID: "peer-a", Name: "Peer A", Token: "tok"},
			},
		},
		Service: originSvc,
		Hub:     hub,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	var sawAboneFilter atomic.Bool
	originHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/posts") && r.URL.Query().Get("abone") == "true" && r.URL.Query().Get("up_to_res") == "3" {
			sawAboneFilter.Store(true)
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	defer originHTTP.Close()

	// Listener setup
	listenerStore := newSubscriberTestStore(t)
	listenerReg := bbs.NewProviderRegistry(listenerStore.Key())
	listenerReg.Register(listenerStore)
	listenerSvc := bbs.NewService(listenerReg, listenerStore, bbs.NewIdentityGenerator([]byte("listener-secret-key-32-bytes!!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     "prod",
			Label:   "Prod",
			BaseURL: originHTTP.URL,
			Token:   "tok",
		},
		Store: listenerStore,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	listenerReg.Register(rp)

	guildID := snowflake.ID(1001)
	mount := &bbs.BoardMount{
		BoardID:     board.ID,
		ProviderKey: rp.Key(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(2001),
		Locale:      "ja",
		Active:      true,
	}
	if err := listenerStore.CreateBoardMount(ctx, mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}

	discordThreadID := snowflake.ID(3001)
	msg1ID := snowflake.ID(4001)
	msg2ID := snowflake.ID(4002)
	msg3ID := snowflake.ID(4003)

	tm := &bbs.ThreadMirror{
		ThreadID:        thread.ID,
		BoardMountID:    mount.ID,
		GuildID:         guildID,
		DiscordThreadID: discordThreadID,
		SyncedUpToRes:   3,
		CreatedAt:       time.Now(),
	}
	pm1 := &bbs.PostMirror{
		PostID:           post1.ID,
		ThreadID:         thread.ID,
		ResNumber:        1,
		GuildID:          guildID,
		DiscordMessageID: msg1ID,
	}
	if err := listenerStore.CreateThreadAndPostMirror(ctx, tm, pm1); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}
	for _, pm := range []*bbs.PostMirror{
		{PostID: post2.ID, ThreadID: thread.ID, ResNumber: 2, ThreadMirrorID: tm.ID, GuildID: guildID, DiscordMessageID: msg2ID},
		{PostID: post3.ID, ThreadID: thread.ID, ResNumber: 3, ThreadMirrorID: tm.ID, GuildID: guildID, DiscordMessageID: msg3ID},
	} {
		if err := listenerStore.CreatePostMirror(ctx, pm); err != nil {
			t.Fatalf("CreatePostMirror failed: %v", err)
		}
	}

	var mu sync.Mutex
	var editedMessagePaths []string
	var editedBodies []string
	discordClient := newSubscriberMockDiscordClient(t, func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		if req.Method == http.MethodPatch && strings.Contains(p, "/messages/") {
			raw, _ := io.ReadAll(req.Body)
			mu.Lock()
			editedMessagePaths = append(editedMessagePaths, p)
			editedBodies = append(editedBodies, string(raw))
			mu.Unlock()
			return subscriberJSONResponse(http.StatusOK, map[string]any{"id": msg2ID.String()}), nil
		}
		return subscriberJSONResponse(http.StatusOK, map[string]any{"id": "1"}), nil
	})

	syncer := discordsync.NewSyncer(listenerSvc)
	sub := NewSubscriber(rp, listenerSvc, syncer)

	// Pass 1: resync reconciles aboned post #2.
	sub.resyncMountedBoards(ctx, discordClient, nil)

	if !sawAboneFilter.Load() {
		t.Fatal("expected listener to query Origin with abone=true&up_to_res=3")
	}

	mu.Lock()
	gotPaths := append([]string(nil), editedMessagePaths...)
	gotBodies := append([]string(nil), editedBodies...)
	mu.Unlock()

	expectedPath := fmt.Sprintf("/channels/%d/messages/%d", discordThreadID, msg2ID)
	if len(gotPaths) != 1 || gotPaths[0] != expectedPath {
		t.Fatalf("expected exactly 1 UpdateMessage for post #2 (%s), got %v", expectedPath, gotPaths)
	}
	if strings.Contains(gotBodies[0], "rule breaking post") {
		t.Fatalf("expected redacted abone body in UpdateMessage, got %s", gotBodies[0])
	}

	gotPM2, err := listenerStore.GetPostMirrorByPostAndGuild(ctx, post2.ID, guildID)
	if err != nil {
		t.Fatalf("GetPostMirrorByPostAndGuild failed: %v", err)
	}
	if !gotPM2.AboneSynced {
		t.Fatal("expected post #2 mirror to be marked AboneSynced=true after successful edit")
	}
	gotPM1, _ := listenerStore.GetPostMirrorByPostAndGuild(ctx, post1.ID, guildID)
	if gotPM1.AboneSynced {
		t.Fatal("expected non-aboned post #1 mirror to remain AboneSynced=false")
	}

	// Pass 2: consecutive resync must perform ZERO Discord UpdateMessage calls.
	mu.Lock()
	editedMessagePaths = nil
	mu.Unlock()

	sub.resyncMountedBoards(ctx, discordClient, nil)

	mu.Lock()
	secondPassEdits := len(editedMessagePaths)
	mu.Unlock()
	if secondPassEdits != 0 {
		t.Fatalf("expected 0 UpdateMessage calls on second consecutive resync, got %d", secondPassEdits)
	}
}

func TestSubscriber_ResyncReconcilesAbonedPosts_UnfilteredFallbackOrigin(t *testing.T) {
	if err := i18n.LoadLocales("../../../locales"); err != nil {
		t.Fatalf("load locales failed: %v", err)
	}
	ctx := context.Background()

	boardID := uuid.New()
	threadID := uuid.New()
	post1ID := uuid.New()
	post2ID := uuid.New()
	post3ID := uuid.New()
	post4ID := uuid.New()
	now := time.Now().UTC()

	allPosts := []bbs.Post{
		{ID: post1ID, ThreadID: threadID, ResNumber: 1, Name: "OP", Body: "normal 1", Abone: false, CreatedAt: now},
		{ID: post2ID, ThreadID: threadID, ResNumber: 2, Name: "User2", Body: "deleted 2", Abone: true, AboneReason: "spam", CreatedAt: now},
		{ID: post3ID, ThreadID: threadID, ResNumber: 3, Name: "User3", Body: "normal 3", Abone: false, CreatedAt: now},
		{ID: post4ID, ThreadID: threadID, ResNumber: 4, Name: "User4", Body: "deleted 4 beyond synced", Abone: true, CreatedAt: now},
	}

	// Simulate an older ProtocolVersion 2 Origin that ignores `abone` and `up_to_res` query parameters.
	legacyOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+boardID.String():
			_ = json.NewEncoder(w).Encode(bbs.Board{
				ID:    boardID,
				Scope: bbs.ScopeGlobal,
				Name:  "Legacy Board",
				Rules: bbs.BoardRules{MaxRes: 100}.Normalize(),
			})
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+boardID.String()+"/threads":
			_ = json.NewEncoder(w).Encode(ThreadListResponse{Threads: []bbs.Thread{}})
		case r.URL.Path == "/api/v1/bbs/federation/threads/"+threadID.String():
			_ = json.NewEncoder(w).Encode(bbs.Thread{
				ID:       threadID,
				BoardID:  boardID,
				Title:    "Legacy Thread",
				Status:   bbs.ThreadStatusActive,
				ResCount: 4,
				Rules:    bbs.BoardRules{MaxRes: 100}.Normalize(),
			})
		case r.URL.Path == "/api/v1/bbs/federation/threads/"+threadID.String()+"/posts":
			if ar := r.URL.Query().Get("after_res"); ar != "" {
				// Return no new posts for this test to isolate abone reconciliation.
				_ = json.NewEncoder(w).Encode(PostListResponse{Posts: []bbs.Post{}})
				return
			}
			// Ignore `abone` and `up_to_res` completely and return all posts!
			_ = json.NewEncoder(w).Encode(PostListResponse{Posts: allPosts})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer legacyOrigin.Close()

	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("listener-secret-key-32-bytes!!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "legacy", Label: "Legacy", BaseURL: legacyOrigin.URL, Token: "tok"},
		Store:  store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	guildID := snowflake.ID(1002)
	mount := &bbs.BoardMount{
		BoardID:     boardID,
		ProviderKey: rp.Key(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(2002),
		Locale:      "ja",
		Active:      true,
	}
	if err := store.CreateBoardMount(ctx, mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}

	discordThreadID := snowflake.ID(3002)
	msg1ID := snowflake.ID(4101)
	msg2ID := snowflake.ID(4102)
	msg3ID := snowflake.ID(4103)

	tm := &bbs.ThreadMirror{
		ThreadID:        threadID,
		BoardMountID:    mount.ID,
		GuildID:         guildID,
		DiscordThreadID: discordThreadID,
		SyncedUpToRes:   3,
		CreatedAt:       now,
	}
	if err := store.CreateThreadAndPostMirror(ctx, tm, &bbs.PostMirror{
		PostID: post1ID, ThreadID: threadID, ResNumber: 1, GuildID: guildID, DiscordMessageID: msg1ID,
	}); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}
	for _, pm := range []*bbs.PostMirror{
		{PostID: post2ID, ThreadID: threadID, ResNumber: 2, ThreadMirrorID: tm.ID, GuildID: guildID, DiscordMessageID: msg2ID},
		{PostID: post3ID, ThreadID: threadID, ResNumber: 3, ThreadMirrorID: tm.ID, GuildID: guildID, DiscordMessageID: msg3ID},
	} {
		if err := store.CreatePostMirror(ctx, pm); err != nil {
			t.Fatalf("CreatePostMirror failed: %v", err)
		}
	}

	var mu sync.Mutex
	var editedPaths []string
	discordClient := newSubscriberMockDiscordClient(t, func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		if req.Method == http.MethodPatch && strings.Contains(p, "/messages/") {
			mu.Lock()
			editedPaths = append(editedPaths, p)
			mu.Unlock()
			return subscriberJSONResponse(http.StatusOK, map[string]any{"id": msg2ID.String()}), nil
		}
		return subscriberJSONResponse(http.StatusOK, map[string]any{"id": "1"}), nil
	})

	sub := NewSubscriber(rp, svc, discordsync.NewSyncer(svc))
	sub.resyncMountedBoards(ctx, discordClient, nil)

	mu.Lock()
	gotPaths := append([]string(nil), editedPaths...)
	mu.Unlock()

	expectedPath := fmt.Sprintf("/channels/%d/messages/%d", discordThreadID, msg2ID)
	if len(gotPaths) != 1 || gotPaths[0] != expectedPath {
		t.Fatalf("expected only aboned post #2 (%s) to be edited from unfiltered fallback response, got %v", expectedPath, gotPaths)
	}

	gotPM2, err := store.GetPostMirrorByPostAndGuild(ctx, post2ID, guildID)
	if err != nil || !gotPM2.AboneSynced {
		t.Fatalf("expected post #2 mirror AboneSynced=true, got %+v err=%v", gotPM2, err)
	}
}

func TestSubscriber_ResyncReconcilesAbonedPostInArchivedThread(t *testing.T) {
	if err := i18n.LoadLocales("../../../locales"); err != nil {
		t.Fatalf("load locales failed: %v", err)
	}
	ctx := context.Background()

	boardID := uuid.New()
	threadID := uuid.New()
	post1ID := uuid.New()
	post2ID := uuid.New()
	now := time.Now().UTC()

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+boardID.String():
			_ = json.NewEncoder(w).Encode(bbs.Board{
				ID:    boardID,
				Scope: bbs.ScopeGlobal,
				Name:  "Archived Board",
				Rules: bbs.BoardRules{MaxRes: 100}.Normalize(),
			})
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+boardID.String()+"/threads":
			_ = json.NewEncoder(w).Encode(ThreadListResponse{Threads: []bbs.Thread{}})
		case r.URL.Path == "/api/v1/bbs/federation/threads/"+threadID.String():
			_ = json.NewEncoder(w).Encode(bbs.Thread{
				ID:       threadID,
				BoardID:  boardID,
				Title:    "Already Archived Thread",
				Status:   bbs.ThreadStatusArchived,
				ResCount: 2,
				Rules:    bbs.BoardRules{MaxRes: 100}.Normalize(),
			})
		case r.URL.Path == "/api/v1/bbs/federation/threads/"+threadID.String()+"/posts":
			if r.URL.Query().Get("abone") == "true" {
				_ = json.NewEncoder(w).Encode(PostListResponse{
					Posts: []bbs.Post{
						{ID: post2ID, ThreadID: threadID, ResNumber: 2, Name: "User2", Body: "secret", Abone: true, CreatedAt: now},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(PostListResponse{Posts: []bbs.Post{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOrigin.Close()

	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("listener-secret-key-32-bytes!!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"},
		Store:  store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	guildID := snowflake.ID(1003)
	mount := &bbs.BoardMount{
		BoardID:     boardID,
		ProviderKey: rp.Key(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(2003),
		Locale:      "ja",
		Active:      true,
	}
	if err := store.CreateBoardMount(ctx, mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}

	discordThreadID := snowflake.ID(3003)
	msg1ID := snowflake.ID(4201)
	msg2ID := snowflake.ID(4202)
	tm := &bbs.ThreadMirror{
		ThreadID:        threadID,
		BoardMountID:    mount.ID,
		GuildID:         guildID,
		DiscordThreadID: discordThreadID,
		SyncedUpToRes:   2,
		ArchivedSynced:  true,
		CreatedAt:       now,
	}
	if err := store.CreateThreadAndPostMirror(ctx, tm, &bbs.PostMirror{
		PostID: post1ID, ThreadID: threadID, ResNumber: 1, GuildID: guildID, DiscordMessageID: msg1ID,
	}); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}
	if err := store.CreatePostMirror(ctx, &bbs.PostMirror{
		PostID: post2ID, ThreadID: threadID, ResNumber: 2, ThreadMirrorID: tm.ID, GuildID: guildID, DiscordMessageID: msg2ID,
	}); err != nil {
		t.Fatalf("CreatePostMirror failed: %v", err)
	}

	var mu sync.Mutex
	threadArchived := true
	threadLocked := true
	editCalls := 0
	discordClient := newSubscriberMockDiscordClient(t, func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPatch && p == fmt.Sprintf("/channels/%d/messages/%d", discordThreadID, msg2ID):
			if threadArchived {
				return subscriberJSONResponse(http.StatusBadRequest, map[string]any{
					"code":    discordsync.JSONErrThreadArchived,
					"message": "Thread is archived",
				}), nil
			}
			editCalls++
			return subscriberJSONResponse(http.StatusOK, map[string]any{"id": msg2ID.String()}), nil
		case req.Method == http.MethodPatch && p == fmt.Sprintf("/channels/%d", discordThreadID):
			raw, _ := io.ReadAll(req.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			if v, ok := payload["archived"].(bool); ok {
				threadArchived = v
			}
			if v, ok := payload["locked"].(bool); ok {
				threadLocked = v
			}
			return subscriberJSONResponse(http.StatusOK, map[string]any{"id": discordThreadID.String(), "type": 11}), nil
		default:
			return subscriberJSONResponse(http.StatusOK, map[string]any{"id": "1"}), nil
		}
	})

	sub := NewSubscriber(rp, svc, discordsync.NewSyncer(svc))
	sub.resyncMountedBoards(ctx, discordClient, nil)

	mu.Lock()
	gotEdits := editCalls
	gotArchived := threadArchived
	gotLocked := threadLocked
	mu.Unlock()

	if gotEdits != 1 {
		t.Fatalf("expected 1 message edit after unarchive retry, got %d", gotEdits)
	}
	if !gotArchived || !gotLocked {
		t.Fatalf("expected archived thread to remain archived=true and locked=true, got archived=%v locked=%v", gotArchived, gotLocked)
	}

	gotPM2, err := store.GetPostMirrorByPostAndGuild(ctx, post2ID, guildID)
	if err != nil || !gotPM2.AboneSynced {
		t.Fatalf("expected post #2 mirror AboneSynced=true, got %+v err=%v", gotPM2, err)
	}
}

func TestSubscriber_ResyncRetriesAbonedPostAfterTransientError(t *testing.T) {
	if err := i18n.LoadLocales("../../../locales"); err != nil {
		t.Fatalf("load locales failed: %v", err)
	}
	ctx := context.Background()

	boardID := uuid.New()
	threadID := uuid.New()
	post1ID := uuid.New()
	post2ID := uuid.New()
	now := time.Now().UTC()

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+boardID.String():
			_ = json.NewEncoder(w).Encode(bbs.Board{
				ID:    boardID,
				Scope: bbs.ScopeGlobal,
				Name:  "Retry Board",
				Rules: bbs.BoardRules{MaxRes: 100}.Normalize(),
			})
		case r.URL.Path == "/api/v1/bbs/federation/boards/"+boardID.String()+"/threads":
			_ = json.NewEncoder(w).Encode(ThreadListResponse{Threads: []bbs.Thread{}})
		case r.URL.Path == "/api/v1/bbs/federation/threads/"+threadID.String():
			_ = json.NewEncoder(w).Encode(bbs.Thread{
				ID:       threadID,
				BoardID:  boardID,
				Title:    "Retry Thread",
				Status:   bbs.ThreadStatusActive,
				ResCount: 2,
				Rules:    bbs.BoardRules{MaxRes: 100}.Normalize(),
			})
		case r.URL.Path == "/api/v1/bbs/federation/threads/"+threadID.String()+"/posts":
			if r.URL.Query().Get("abone") == "true" {
				_ = json.NewEncoder(w).Encode(PostListResponse{
					Posts: []bbs.Post{
						{ID: post2ID, ThreadID: threadID, ResNumber: 2, Name: "User2", Body: "bad", Abone: true, CreatedAt: now},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(PostListResponse{Posts: []bbs.Post{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeOrigin.Close()

	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("listener-secret-key-32-bytes!!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"},
		Store:  store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	guildID := snowflake.ID(1004)
	mount := &bbs.BoardMount{
		BoardID:     boardID,
		ProviderKey: rp.Key(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(2004),
		Locale:      "ja",
		Active:      true,
	}
	if err := store.CreateBoardMount(ctx, mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}

	discordThreadID := snowflake.ID(3004)
	msg1ID := snowflake.ID(4301)
	msg2ID := snowflake.ID(4302)
	tm := &bbs.ThreadMirror{
		ThreadID:        threadID,
		BoardMountID:    mount.ID,
		GuildID:         guildID,
		DiscordThreadID: discordThreadID,
		SyncedUpToRes:   2,
		CreatedAt:       now,
	}
	if err := store.CreateThreadAndPostMirror(ctx, tm, &bbs.PostMirror{
		PostID: post1ID, ThreadID: threadID, ResNumber: 1, GuildID: guildID, DiscordMessageID: msg1ID,
	}); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}
	if err := store.CreatePostMirror(ctx, &bbs.PostMirror{
		PostID: post2ID, ThreadID: threadID, ResNumber: 2, ThreadMirrorID: tm.ID, GuildID: guildID, DiscordMessageID: msg2ID,
	}); err != nil {
		t.Fatalf("CreatePostMirror failed: %v", err)
	}

	var failEdit atomic.Bool
	failEdit.Store(true)
	var editAttempts atomic.Int32

	discordClient := newSubscriberMockDiscordClient(t, func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		if req.Method == http.MethodPatch && strings.Contains(p, "/messages/") {
			editAttempts.Add(1)
			if failEdit.Load() {
				return subscriberJSONResponse(http.StatusInternalServerError, map[string]any{"message": "transient error"}), nil
			}
			return subscriberJSONResponse(http.StatusOK, map[string]any{"id": msg2ID.String()}), nil
		}
		return subscriberJSONResponse(http.StatusOK, map[string]any{"id": "1"}), nil
	})

	sub := NewSubscriber(rp, svc, discordsync.NewSyncer(svc))

	// First resync fails with HTTP 500 -> mirror must remain unsynced.
	sub.resyncMountedBoards(ctx, discordClient, nil)
	gotPM2, err := store.GetPostMirrorByPostAndGuild(ctx, post2ID, guildID)
	if err != nil {
		t.Fatalf("GetPostMirrorByPostAndGuild failed: %v", err)
	}
	if gotPM2.AboneSynced {
		t.Fatal("expected PostMirror.AboneSynced=false after transient 500 error")
	}

	// Second resync succeeds -> mirror becomes synced.
	failEdit.Store(false)
	sub.resyncMountedBoards(ctx, discordClient, nil)
	gotPM2, err = store.GetPostMirrorByPostAndGuild(ctx, post2ID, guildID)
	if err != nil {
		t.Fatalf("GetPostMirrorByPostAndGuild failed: %v", err)
	}
	if !gotPM2.AboneSynced {
		t.Fatal("expected PostMirror.AboneSynced=true after retry succeeded")
	}
	if editAttempts.Load() != 2 {
		t.Fatalf("expected 2 total edit attempts (1 failed + 1 retry), got %d", editAttempts.Load())
	}

	// Third resync -> zero additional edits.
	sub.resyncMountedBoards(ctx, discordClient, nil)
	if editAttempts.Load() != 2 {
		t.Fatalf("expected no additional edits after AboneSynced=true, got %d", editAttempts.Load())
	}
}

func TestSubscriber_LiveEventPostAbonedMarksSyncedOnSuccessAnd404(t *testing.T) {
	if err := i18n.LoadLocales("../../../locales"); err != nil {
		t.Fatalf("load locales failed: %v", err)
	}
	ctx := context.Background()

	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("listener-secret-key-32-bytes!!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: "http://127.0.0.1:1", Token: "tok"},
		Store:  store,
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	boardID := uuid.New()
	threadID := uuid.New()
	postOKID := uuid.New()
	post404ID := uuid.New()
	guildID := snowflake.ID(1005)
	discordThreadID := snowflake.ID(3005)
	msgOKID := snowflake.ID(4401)
	msg404ID := snowflake.ID(4402)
	now := time.Now().UTC()

	mount := &bbs.BoardMount{
		BoardID:     boardID,
		ProviderKey: rp.Key(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(2005),
		Locale:      "ja",
		Active:      true,
	}
	if err := store.CreateBoardMount(ctx, mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}
	tm := &bbs.ThreadMirror{
		ThreadID:        threadID,
		BoardMountID:    mount.ID,
		GuildID:         guildID,
		DiscordThreadID: discordThreadID,
		SyncedUpToRes:   2,
		CreatedAt:       now,
	}
	if err := store.CreateThreadAndPostMirror(ctx, tm, &bbs.PostMirror{
		PostID: postOKID, ThreadID: threadID, ResNumber: 1, GuildID: guildID, DiscordMessageID: msgOKID,
	}); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}
	if err := store.CreatePostMirror(ctx, &bbs.PostMirror{
		PostID: post404ID, ThreadID: threadID, ResNumber: 2, ThreadMirrorID: tm.ID, GuildID: guildID, DiscordMessageID: msg404ID,
	}); err != nil {
		t.Fatalf("CreatePostMirror failed: %v", err)
	}

	var editCalls atomic.Int32
	discordClient := newSubscriberMockDiscordClient(t, func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		if req.Method == http.MethodPatch && strings.Contains(p, "/messages/") {
			editCalls.Add(1)
			if strings.HasSuffix(p, fmt.Sprintf("/messages/%d", msg404ID)) {
				return subscriberJSONResponse(http.StatusNotFound, map[string]any{
					"code":    discordsync.JSONErrUnknownMessage,
					"message": "Unknown Message",
				}), nil
			}
			return subscriberJSONResponse(http.StatusOK, map[string]any{"id": msgOKID.String()}), nil
		}
		return subscriberJSONResponse(http.StatusOK, map[string]any{"id": "1"}), nil
	})

	sub := NewSubscriber(rp, svc, discordsync.NewSyncer(svc))
	th := bbs.Thread{ID: threadID, BoardID: boardID, Title: "Live Thread", Status: bbs.ThreadStatusActive, Rules: bbs.BoardRules{MaxRes: 100}.Normalize()}

	sub.handleWireEvent(ctx, discordClient, WireEvent{
		Type:    bbs.EventPostAboned,
		BoardID: boardID,
		Thread:  &th,
		Post:    &bbs.Post{ID: postOKID, ThreadID: threadID, ResNumber: 1, Abone: true, CreatedAt: now},
	})
	sub.handleWireEvent(ctx, discordClient, WireEvent{
		Type:    bbs.EventPostAboned,
		BoardID: boardID,
		Thread:  &th,
		Post:    &bbs.Post{ID: post404ID, ThreadID: threadID, ResNumber: 2, Abone: true, CreatedAt: now},
	})

	pmOK, _ := store.GetPostMirrorByPostAndGuild(ctx, postOKID, guildID)
	if !pmOK.AboneSynced {
		t.Fatal("expected live EventPostAboned 200 OK to mark AboneSynced=true")
	}
	pm404, _ := store.GetPostMirrorByPostAndGuild(ctx, post404ID, guildID)
	if !pm404.AboneSynced {
		t.Fatal("expected live EventPostAboned 404 Unknown Message to mark AboneSynced=true")
	}
	if editCalls.Load() != 2 {
		t.Fatalf("expected 2 edit calls, got %d", editCalls.Load())
	}

	// Calling handleWireEvent again must skip both already-synced mirrors.
	sub.handleWireEvent(ctx, discordClient, WireEvent{
		Type:    bbs.EventPostAboned,
		BoardID: boardID,
		Thread:  &th,
		Post:    &bbs.Post{ID: postOKID, ThreadID: threadID, ResNumber: 1, Abone: true, CreatedAt: now},
	})
	if editCalls.Load() != 2 {
		t.Fatalf("expected 0 extra edit calls for already-synced mirror, got %d", editCalls.Load())
	}
}

func TestServer_HandleListPosts_AboneAndUpToResFilters(t *testing.T) {
	ctx := context.Background()
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("origin-secret-key-32-bytes-long!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	cat, err := store.CreateCategory(ctx, bbs.CreateCategoryInput{Scope: bbs.ScopeGlobal, Slug: "c", Name: "C"})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := store.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID, Scope: bbs.ScopeGlobal, Slug: "b", Name: "B", Rules: bbs.BoardRules{MaxRes: 100}.Normalize(),
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}
	thread, _, err := store.CreateThread(ctx, bbs.CreateThreadRecord{
		BoardID: board.ID, Title: "Filter Thread", Rules: board.Rules,
		FirstPost: bbs.CreatePostRecord{Name: "OP", Body: "1"},
	})
	if err != nil {
		t.Fatalf("CreateThread failed: %v", err)
	}
	p2, _, err := store.CreatePost(ctx, bbs.CreatePostRecord{ThreadID: thread.ID, Name: "U2", Body: "2"})
	if err != nil {
		t.Fatalf("CreatePost 2 failed: %v", err)
	}
	p3, _, err := store.CreatePost(ctx, bbs.CreatePostRecord{ThreadID: thread.ID, Name: "U3", Body: "3"})
	if err != nil {
		t.Fatalf("CreatePost 3 failed: %v", err)
	}
	if _, err := store.AbonePost(ctx, p2.ID, "r2"); err != nil {
		t.Fatalf("AbonePost 2 failed: %v", err)
	}
	if _, err := store.AbonePost(ctx, p3.ID, "r3"); err != nil {
		t.Fatalf("AbonePost 3 failed: %v", err)
	}

	srv, err := NewServer(ServerDeps{
		Config: ServerConfig{
			Enabled:   true,
			PublicURL: "https://origin.example.com",
			Peers:     []PeerConfig{{ID: "peer-a", Name: "Peer A", Token: "tok"}},
		},
		Service: svc,
		Hub:     NewEventHub(16),
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	doGet := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/bbs/federation/threads/"+thread.ID.String()+"/posts"+query, nil)
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// abone=true returns #2 and #3
	rec := doGet("?abone=true")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for ?abone=true, got %d: %s", rec.Code, rec.Body.String())
	}
	var out PostListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(out.Posts) != 2 || out.Posts[0].ResNumber != 2 || out.Posts[1].ResNumber != 3 {
		t.Fatalf("expected aboned posts [2, 3], got %+v", out.Posts)
	}

	// abone=true&up_to_res=2 returns only #2
	rec = doGet("?abone=true&up_to_res=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for ?abone=true&up_to_res=2, got %d", rec.Code)
	}
	out = PostListResponse{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Posts) != 1 || out.Posts[0].ResNumber != 2 {
		t.Fatalf("expected aboned post [2], got %+v", out.Posts)
	}

	// abone=false returns only #1
	rec = doGet("?abone=false")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for ?abone=false, got %d", rec.Code)
	}
	out = PostListResponse{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Posts) != 1 || out.Posts[0].ResNumber != 1 {
		t.Fatalf("expected non-aboned post [1], got %+v", out.Posts)
	}

	// invalid abone / up_to_res return 400
	if rec := doGet("?abone=notabool"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid abone, got %d", rec.Code)
	}
	if rec := doGet("?up_to_res=-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid up_to_res, got %d", rec.Code)
	}
}
