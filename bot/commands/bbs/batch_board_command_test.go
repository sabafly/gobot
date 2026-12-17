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

package bbs

import (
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
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	bbscore "github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/federation"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
	"github.com/sabafly/gobot/internal/i18n"
)

func TestHandleBoardList_And_AutocompleteSubscribedGlobalBoards_BatchAndZeroCrossProbes(t *testing.T) {
	if err := i18n.LoadLocales("../../../locales"); err != nil {
		t.Fatalf("load locales failed: %v", err)
	}
	ctx := context.Background()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("AutoMigrate failed: %v", err)
	}
	if err := gormstore.DropCrossProviderForeignKeys(db); err != nil {
		t.Fatalf("DropCrossProviderForeignKeys failed: %v", err)
	}

	store := gormstore.New(db)
	guildID := snowflake.ID(920001)
	adminID := snowflake.ID(920002)

	localCat, err := store.CreateCategory(ctx, bbscore.CreateCategoryInput{
		Scope:       bbscore.ScopeLocal,
		GuildID:     &guildID,
		ProviderKey: bbscore.DefaultProviderKey,
		Slug:        "local-cat",
		Name:        "LocalCat",
	})
	if err != nil {
		t.Fatalf("CreateCategory(local) failed: %v", err)
	}
	globalCat, err := store.CreateCategory(ctx, bbscore.CreateCategoryInput{
		Scope:       bbscore.ScopeGlobal,
		ProviderKey: bbscore.DefaultProviderKey,
		Slug:        "global-cat",
		Name:        "GlobalCat",
	})
	if err != nil {
		t.Fatalf("CreateCategory(global) failed: %v", err)
	}

	localBoard1, err := store.CreateBoard(ctx, bbscore.CreateBoardInput{
		CategoryID:  localCat.ID,
		Scope:       bbscore.ScopeLocal,
		GuildID:     &guildID,
		ProviderKey: bbscore.DefaultProviderKey,
		Slug:        "local-1",
		Name:        "LocalBoardOne",
	})
	if err != nil {
		t.Fatalf("CreateBoard(local1) failed: %v", err)
	}
	localBoard2, err := store.CreateBoard(ctx, bbscore.CreateBoardInput{
		CategoryID:  localCat.ID,
		Scope:       bbscore.ScopeLocal,
		GuildID:     &guildID,
		ProviderKey: bbscore.DefaultProviderKey,
		Slug:        "local-2",
		Name:        "LocalBoardTwo",
	})
	if err != nil {
		t.Fatalf("CreateBoard(local2) failed: %v", err)
	}
	nativeGlobalBoard, err := store.CreateBoard(ctx, bbscore.CreateBoardInput{
		CategoryID:  globalCat.ID,
		Scope:       bbscore.ScopeGlobal,
		ProviderKey: bbscore.DefaultProviderKey,
		Slug:        "native-global",
		Name:        "NativeGlobalBoard",
	})
	if err != nil {
		t.Fatalf("CreateBoard(nativeGlobal) failed: %v", err)
	}

	remoteCatID := uuid.New()
	remoteBoard := bbscore.Board{
		ID:         uuid.New(),
		CategoryID: remoteCatID,
		Scope:      bbscore.ScopeGlobal,
		Slug:       "remote-global",
		Name:       "RemoteGlobalBoard",
	}

	var peerAGetBoardProbes atomic.Int64
	peerASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/bbs/federation/capabilities":
			_ = json.NewEncoder(w).Encode(federation.CapabilitiesResponse{ProtocolVersion: federation.ProtocolVersion, PolicyVersion: "v1"})
		case r.URL.Path == "/api/v1/bbs/federation/categories":
			_ = json.NewEncoder(w).Encode(federation.CategoryListResponse{Categories: []bbscore.Category{{ID: remoteCatID, Scope: bbscore.ScopeGlobal, Slug: "rcat", Name: "RCat"}}})
		case r.URL.Path == "/api/v1/bbs/federation/boards":
			_ = json.NewEncoder(w).Encode(federation.BoardListResponse{Boards: []bbscore.Board{remoteBoard}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/bbs/federation/boards/"):
			peerAGetBoardProbes.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer peerASrv.Close()

	var unmountedPeerRequests atomic.Int64
	unmountedPeerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unmountedPeerRequests.Add(1)
		http.NotFound(w, r)
	}))
	defer unmountedPeerSrv.Close()

	provA, err := federation.NewRemoteProvider(federation.RemoteProviderDeps{
		Config: federation.RemoteConfig{Key: "peer-a", Label: "PeerA", BaseURL: peerASrv.URL, Token: "test-token-a", CacheTTL: time.Minute},
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider(A) failed: %v", err)
	}
	provUnmounted, err := federation.NewRemoteProvider(federation.RemoteProviderDeps{
		Config: federation.RemoteConfig{Key: "peer-unmounted", Label: "PeerUnmounted", BaseURL: unmountedPeerSrv.URL, Token: "test-token-u", CacheTTL: time.Minute},
	})
	if err != nil {
		t.Fatalf("NewRemoteProvider(Unmounted) failed: %v", err)
	}

	// Seed mounts in explicit order: local1, nativeGlobal, remoteGlobal, local2.
	baseTime := time.Now().Add(-10 * time.Minute)
	seedMounts := []bbscore.BoardMount{
		{BoardID: localBoard1.ID, ProviderKey: bbscore.DefaultProviderKey, GuildID: guildID, ChannelID: 930001, IsForum: true, Active: true, CreatedAt: baseTime},
		{BoardID: nativeGlobalBoard.ID, ProviderKey: bbscore.DefaultProviderKey, GuildID: guildID, ChannelID: 930002, IsForum: false, Active: true, CreatedAt: baseTime.Add(time.Minute)},
		{BoardID: remoteBoard.ID, ProviderKey: provA.Key(), GuildID: guildID, ChannelID: 930003, IsForum: true, Active: true, CreatedAt: baseTime.Add(2 * time.Minute)},
		{BoardID: localBoard2.ID, ProviderKey: bbscore.DefaultProviderKey, GuildID: guildID, ChannelID: 930004, IsForum: false, Active: true, CreatedAt: baseTime.Add(3 * time.Minute)},
	}
	for i := range seedMounts {
		if err := store.CreateBoardMount(ctx, &seedMounts[i]); err != nil {
			t.Fatalf("CreateBoardMount(%d) failed: %v", i, err)
		}
	}

	reg := bbscore.NewProviderRegistry(bbscore.DefaultProviderKey)
	reg.Register(store)
	reg.Register(provA)
	reg.Register(provUnmounted)
	svc := bbscore.NewService(reg, store, nil, nil, []snowflake.ID{adminID})
	sys := NewSystem(&components.Components{}, svc, nil, nil)
	cmd := &bbsCommand{sys: sys}

	var boardSQLQueries atomic.Int64
	if err := db.Callback().Query().After("gorm:query").Register("test:cmd_count_board_sql", func(tx *gorm.DB) {
		if tx.Statement != nil && strings.Contains(tx.Statement.SQL.String(), "bbs_boards") {
			boardSQLQueries.Add(1)
		}
	}); err != nil {
		t.Fatalf("register query callback failed: %v", err)
	}

	// --- 1. Test handleBoardList ---
	var mu sync.Mutex
	var deferredBeforeSQL bool
	var sawDefer bool
	var editedResponseBody string

	mockRestClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
				raw, _ := io.ReadAll(req.Body)
				mu.Lock()
				editedResponseBody = string(raw)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"1"}`)),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
				Request:    req,
			}, nil
		}),
	}
	client := &bot.Client{
		Rest: rest.New(rest.NewClient("Bot test", rest.WithHTTPClient(mockRestClient))),
	}

	data, cmdEv := newInternalCommandEvent(t, client, guildID, adminID, nil, func(respType discord.InteractionResponseType, _ discord.InteractionResponseData) {
		if respType == discord.InteractionResponseTypeDeferredCreateMessage {
			sawDefer = true
			deferredBeforeSQL = boardSQLQueries.Load() == 0
		}
	})
	cmdEv.Member().Permissions = discord.PermissionsAll
	if err := cmd.handleBoardList(data, cmdEv); err != nil {
		t.Fatalf("handleBoardList returned error: %v", err)
	}
	if !sawDefer {
		t.Fatal("expected handleBoardList to call SafeResponder.DeferCreate")
	}
	if !deferredBeforeSQL {
		t.Fatal("expected handleBoardList to defer BEFORE executing SQL board queries")
	}
	if boardSQLQueries.Load() != 1 {
		t.Fatalf("expected 1 native SQL query on bbs_boards in handleBoardList, got %d", boardSQLQueries.Load())
	}
	if peerAGetBoardProbes.Load() != 0 {
		t.Fatalf("expected 0 GetBoard HTTP probes on peerA, got %d", peerAGetBoardProbes.Load())
	}
	if unmountedPeerRequests.Load() != 0 {
		t.Fatalf("expected 0 HTTP probes on unmounted peer, got %d", unmountedPeerRequests.Load())
	}

	mu.Lock()
	body := editedResponseBody
	mu.Unlock()
	idx1 := strings.Index(body, "LocalBoardOne")
	idx2 := strings.Index(body, "NativeGlobalBoard")
	idx3 := strings.Index(body, "RemoteGlobalBoard")
	idx4 := strings.Index(body, "LocalBoardTwo")
	if idx1 < 0 || idx2 < 0 || idx3 < 0 || idx4 < 0 {
		t.Fatalf("expected all 4 mounted boards in handleBoardList reply, got: %s", body)
	}
	if idx1 >= idx2 || idx2 >= idx3 || idx3 >= idx4 {
		t.Fatalf("expected mount ordering to be preserved (%d < %d < %d < %d) in: %s", idx1, idx2, idx3, idx4, body)
	}

	// --- 2. Test autocompleteSubscribedGlobalBoards ---
	boardSQLQueries.Store(0)
	peerAGetBoardProbes.Store(0)
	unmountedPeerRequests.Store(0)

	acPayload, err := json.Marshal(map[string]any{
		"type":           discord.InteractionTypeAutocomplete,
		"id":             snowflake.New(time.Now()).String(),
		"application_id": "999000",
		"token":          "test-ac-token",
		"guild_id":       guildID.String(),
		"channel":        map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": adminID.String(), "username": "admin"},
			"permissions": "8",
		},
		"locale": "ja",
		"data": map[string]any{
			"id":   "1",
			"type": discord.ApplicationCommandTypeSlash,
			"name": "bbs",
			"options": []map[string]any{
				{
					"name":    "board",
					"type":    discord.ApplicationCommandOptionTypeString,
					"value":   "",
					"focused": true,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal autocomplete interaction failed: %v", err)
	}
	var aci discord.AutocompleteInteraction
	if err := json.Unmarshal(acPayload, &aci); err != nil {
		t.Fatalf("unmarshal AutocompleteInteraction failed: %v", err)
	}

	var gotChoices []discord.AutocompleteChoice
	acEv := &handler.AutocompleteEvent{
		AutocompleteInteractionCreate: &events.AutocompleteInteractionCreate{
			GenericEvent:            events.NewGenericEvent(client, 0, 0),
			AutocompleteInteraction: aci,
			Respond: func(_ discord.InteractionResponseType, d discord.InteractionResponseData, _ ...rest.RequestOpt) error {
				if res, ok := d.(discord.AutocompleteResult); ok {
					gotChoices = res.Choices
				}
				return nil
			},
		},
		Ctx: ctx,
	}
	if err := cmd.autocompleteSubscribedGlobalBoards(acEv); err != nil {
		t.Fatalf("autocompleteSubscribedGlobalBoards returned error: %v", err)
	}
	if boardSQLQueries.Load() != 1 {
		t.Fatalf("expected 1 native SQL query on bbs_boards in autocompleteSubscribedGlobalBoards, got %d", boardSQLQueries.Load())
	}
	if peerAGetBoardProbes.Load() != 0 {
		t.Fatalf("expected 0 GetBoard HTTP probes on peerA in autocomplete, got %d", peerAGetBoardProbes.Load())
	}
	if unmountedPeerRequests.Load() != 0 {
		t.Fatalf("expected 0 HTTP probes on unmounted peer in autocomplete, got %d", unmountedPeerRequests.Load())
	}
	if len(gotChoices) != 2 {
		t.Fatalf("expected 2 global choices (native global + remote global), got %d: %#v", len(gotChoices), gotChoices)
	}
	c0, ok0 := gotChoices[0].(discord.AutocompleteChoiceString)
	c1, ok1 := gotChoices[1].(discord.AutocompleteChoiceString)
	if !ok0 || !ok1 {
		t.Fatalf("expected string autocomplete choices, got %#v", gotChoices)
	}
	if c0.Value != nativeGlobalBoard.ID.String() || c1.Value != remoteBoard.ID.String() {
		t.Fatalf("expected choices [%s, %s], got [%s, %s]",
			nativeGlobalBoard.ID, remoteBoard.ID, c0.Value, c1.Value)
	}
	if strings.Contains(fmt.Sprint(gotChoices), "LocalBoard") {
		t.Fatalf("expected local boards to be filtered out, got %#v", gotChoices)
	}
}
