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

package discordsync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

type keyedLockRoundTripFunc func(*http.Request) (*http.Response, error)

func (f keyedLockRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type noopDebounceTimer struct{}

func (noopDebounceTimer) Stop() bool { return true }

func keyedLockJSONResp(status int, body any) *http.Response {
	raw, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

func newConcurrentMockBotClient(rt keyedLockRoundTripFunc) *bot.Client {
	httpClient := &http.Client{Transport: rt}
	return &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Rest: rest.New(rest.NewClient(
			"Bot test-token",
			rest.WithHTTPClient(httpClient),
			rest.WithRateLimiter(rest.NewNoopRateLimiter()),
		)),
		Caches: cache.New(),
	}
}

func newInternalSyncerEnv(tb testing.TB) (*gormstore.Provider, *bbs.Service) {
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
		tb.Fatalf("automigrate failed: %v", err)
	}
	store := gormstore.New(db)
	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	svc := bbs.NewService(
		reg,
		store,
		bbs.NewIdentityGenerator([]byte("syncer-keyed-lock-test-secret-32")),
		bbs.NewPolicyManager(bbs.PolicyConfig{}),
		[]snowflake.ID{snowflake.ID(99999)},
	)
	return store, svc
}

type mirrorFixture struct {
	mount           bbs.BoardMount
	board           bbs.Board
	thread          bbs.Thread
	discordThreadID snowflake.ID
}

func setupMirrorFixtures(tb testing.TB, store *gormstore.Provider, svc *bbs.Service, count int) []mirrorFixture {
	tb.Helper()
	ctx := context.Background()
	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{Scope: bbs.ScopeGlobal, Name: "BenchCat"})
	if err != nil {
		tb.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeGlobal,
		Name:       "BenchBoard",
		Rules:      bbs.BoardRules{MaxRes: 1000}.Normalize(),
	})
	if err != nil {
		tb.Fatalf("CreateBoard failed: %v", err)
	}

	fixtures := make([]mirrorFixture, 0, count)
	for i := range count {
		userID := snowflake.ID(40001 + i)
		if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
			tb.Fatalf("AcceptPolicy %d failed: %v", i, err)
		}
		guildID := snowflake.ID(100000 + i)
		if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: 1}); err != nil {
			tb.Fatalf("SetupGuild %d failed: %v", i, err)
		}
		mount := &bbs.BoardMount{
			ID:        uuid.New(),
			BoardID:   board.ID,
			GuildID:   guildID,
			ChannelID: snowflake.ID(200000 + i),
			Locale:    "ja",
			IsForum:   true,
			Active:    true,
		}
		if err := store.CreateBoardMount(ctx, mount); err != nil {
			tb.Fatalf("CreateBoardMount %d failed: %v", i, err)
		}
		_, thread, firstPost, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
			BoardID: board.ID,
			GuildID: guildID,
			UserID:  userID,
			Title:   fmt.Sprintf("Thread %d", i),
			RawBody: "OP body",
		})
		if err != nil {
			tb.Fatalf("CreateThread %d failed: %v", i, err)
		}
		// Place DiscordThreadIDs spaced sequentially starting at 300000 so index 0 and index 64
		// would collide under a 64-bucket striped lock.
		discordThreadID := snowflake.ID(300000 + i)
		tm := &bbs.ThreadMirror{
			ID:              uuid.New(),
			ThreadID:        thread.ID,
			BoardMountID:    mount.ID,
			GuildID:         guildID,
			DiscordThreadID: discordThreadID,
			SyncedUpToRes:   firstPost.ResNumber,
			CreatedAt:       time.Now(),
		}
		pm := &bbs.PostMirror{
			ID:               uuid.New(),
			PostID:           firstPost.ID,
			ThreadID:         thread.ID,
			ResNumber:        firstPost.ResNumber,
			ThreadMirrorID:   tm.ID,
			GuildID:          guildID,
			DiscordMessageID: snowflake.ID(400000 + i),
			CreatedAt:        time.Now(),
		}
		if err := store.CreateThreadAndPostMirror(ctx, tm, pm); err != nil {
			tb.Fatalf("CreateThreadAndPostMirror %d failed: %v", i, err)
		}
		fixtures = append(fixtures, mirrorFixture{
			mount:           *mount,
			board:           *board,
			thread:          *thread,
			discordThreadID: discordThreadID,
		})
	}
	return fixtures
}

func TestSyncer_MirrorPostToMount_IndependentThreadsNoHeadOfLineBlocking(t *testing.T) {
	ctx := context.Background()
	store, svc := newInternalSyncerEnv(t)
	const numThreads = 66
	fixtures := setupMirrorFixtures(t, store, svc, numThreads)

	blockedPath := fmt.Sprintf("/channels/%d/messages", fixtures[0].discordThreadID)
	blockedStarted := make(chan struct{})
	releaseBlocked := make(chan struct{})
	var blockedFinished atomic.Bool
	var nextMsgID atomic.Int64
	nextMsgID.Store(800000)

	client := newConcurrentMockBotClient(func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		id := snowflake.ID(nextMsgID.Add(1))
		if req.Method == http.MethodPost && p == blockedPath {
			close(blockedStarted)
			<-releaseBlocked
			blockedFinished.Store(true)
			return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": fixtures[0].discordThreadID.String()}), nil
		}
		return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": "1"}), nil
	})

	syncer := NewSyncer(svc)
	syncer.Debouncer = NewControlPanelDebouncerWithTimer(time.Second, func(_ time.Duration, _ func()) DebounceTimer {
		return noopDebounceTimer{}
	})

	var blockedWG sync.WaitGroup
	blockedWG.Add(1)
	go func() {
		defer blockedWG.Done()
		post := bbs.Post{
			ID:        uuid.New(),
			ThreadID:  fixtures[0].thread.ID,
			ResNumber: 2,
			Body:      "slow reply",
			CreatedAt: time.Now(),
		}
		if _, _, err := syncer.mirrorPostToMount(ctx, client, fixtures[0].mount, fixtures[0].board, fixtures[0].thread, post, nil, "ja"); err != nil {
			t.Errorf("blocked mirrorPostToMount failed: %v", err)
		}
	}()

	select {
	case <-blockedStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for blocked thread request to start")
	}

	var otherWG sync.WaitGroup
	for i := 1; i < numThreads; i++ {
		otherWG.Add(1)
		go func(idx int) {
			defer otherWG.Done()
			f := fixtures[idx]
			post := bbs.Post{
				ID:        uuid.New(),
				ThreadID:  f.thread.ID,
				ResNumber: 2,
				Body:      fmt.Sprintf("fast reply %d", idx),
				CreatedAt: time.Now(),
			}
			if _, _, err := syncer.mirrorPostToMount(ctx, client, f.mount, f.board, f.thread, post, nil, "ja"); err != nil {
				t.Errorf("mirrorPostToMount[%d] failed: %v", idx, err)
			}
		}(i)
	}
	otherWG.Wait()

	if blockedFinished.Load() {
		close(releaseBlocked)
		t.Fatal("unrelated threads waited for the blocked thread to finish")
	}

	close(releaseBlocked)
	blockedWG.Wait()
	if got := syncer.threadEditLocks.Len(); got != 0 {
		t.Fatalf("expected threadEditLocks.Len() == 0 after completion, got %d", got)
	}
}

func TestSyncer_MirrorNewThreadToMountLocked_ReleasesMountLockBeforeDownstream(t *testing.T) {
	ctx := context.Background()
	store, svc := newInternalSyncerEnv(t)
	guildID := snowflake.ID(50001)
	userID := snowflake.ID(60001)
	chID := snowflake.ID(70001)

	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: 1}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
		t.Fatalf("AcceptPolicy failed: %v", err)
	}
	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{Scope: bbs.ScopeGlobal, Name: "TextCat"})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeGlobal,
		Name:       "TextBoard",
		Rules:      bbs.BoardRules{MaxRes: 100}.Normalize(),
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}
	mount := &bbs.BoardMount{
		ID:        uuid.New(),
		BoardID:   board.ID,
		GuildID:   guildID,
		ChannelID: chID,
		Locale:    "ja",
		IsForum:   false,
		Active:    true,
	}
	if err := store.CreateBoardMount(ctx, mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}
	_, thread, firstPost, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildID,
		UserID:  userID,
		Title:   "No nested locks",
		RawBody: "OP body",
	})
	if err != nil {
		t.Fatalf("CreateThread failed: %v", err)
	}

	var syncer *Syncer
	var guideChecked atomic.Bool
	var mountLocksDuringGuide atomic.Int32
	var channelLocksDuringGuide atomic.Int32
	var nextID atomic.Int64
	nextID.Store(900000)

	client := newConcurrentMockBotClient(func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		id := snowflake.ID(nextID.Add(1))
		switch {
		case req.Method == http.MethodPost && p == fmt.Sprintf("/channels/%d/threads", chID):
			return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "type": 11}), nil
		case req.Method == http.MethodPost && p == fmt.Sprintf("/channels/%d/messages", chID):
			// This is repositionBoardTextGuide; mountThreadLocks must already be released.
			mountLocksDuringGuide.Store(int32(syncer.mountThreadLocks.Len()))
			channelLocksDuringGuide.Store(int32(syncer.channelGuideLocks.Len()))
			guideChecked.Store(true)
			return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": chID.String()}), nil
		default:
			return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": "1"}), nil
		}
	})

	syncer = NewSyncer(svc)
	syncer.Debouncer = NewControlPanelDebouncerWithTimer(time.Second, func(_ time.Duration, _ func()) DebounceTimer {
		return noopDebounceTimer{}
	})

	if _, _, err := syncer.mirrorNewThreadToMountLocked(ctx, client, *mount, *board, *thread, *firstPost, "ja", 0); err != nil {
		t.Fatalf("mirrorNewThreadToMountLocked failed: %v", err)
	}
	if !guideChecked.Load() {
		t.Fatal("expected repositionBoardTextGuide to be invoked for text channel mount")
	}
	if got := mountLocksDuringGuide.Load(); got != 0 {
		t.Fatalf("expected mountThreadLocks.Len() == 0 during repositionBoardTextGuide, got %d", got)
	}
	if got := channelLocksDuringGuide.Load(); got != 1 {
		t.Fatalf("expected channelGuideLocks.Len() == 1 during repositionBoardTextGuide, got %d", got)
	}
	if got := syncer.mountThreadLocks.Len(); got != 0 {
		t.Fatalf("expected mountThreadLocks.Len() == 0 after return, got %d", got)
	}
	if got := syncer.channelGuideLocks.Len(); got != 0 {
		t.Fatalf("expected channelGuideLocks.Len() == 0 after return, got %d", got)
	}
}

func BenchmarkMirrorPostToMount_IndependentThreads(b *testing.B) {
	ctx := context.Background()
	store, svc := newInternalSyncerEnv(b)
	const numThreads = 66
	fixtures := setupMirrorFixtures(b, store, svc, numThreads)

	blockedPath := fmt.Sprintf("/channels/%d/messages", fixtures[0].discordThreadID)
	var nextMsgID atomic.Int64
	nextMsgID.Store(1000000)

	var (
		blockedStarted chan struct{}
		blockedDone    atomic.Bool
	)

	client := newConcurrentMockBotClient(func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		id := snowflake.ID(nextMsgID.Add(1))
		if req.Method == http.MethodPost && p == blockedPath {
			close(blockedStarted)
			time.Sleep(100 * time.Millisecond)
			blockedDone.Store(true)
			return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": fixtures[0].discordThreadID.String()}), nil
		}
		return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": "1"}), nil
	})

	syncer := NewSyncer(svc)
	syncer.Debouncer = NewControlPanelDebouncerWithTimer(time.Second, func(_ time.Duration, _ func()) DebounceTimer {
		return noopDebounceTimer{}
	})

	var resSeq uint32 = 2
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resNum := resSeq
		resSeq++
		blockedStarted = make(chan struct{})
		blockedDone.Store(false)

		var blockedWG sync.WaitGroup
		blockedWG.Add(1)
		go func() {
			defer blockedWG.Done()
			post := bbs.Post{
				ID:        uuid.New(),
				ThreadID:  fixtures[0].thread.ID,
				ResNumber: resNum,
				Body:      "slow reply",
				CreatedAt: time.Now(),
			}
			if _, _, err := syncer.mirrorPostToMount(ctx, client, fixtures[0].mount, fixtures[0].board, fixtures[0].thread, post, nil, "ja"); err != nil {
				b.Errorf("blocked mirrorPostToMount failed: %v", err)
			}
		}()

		<-blockedStarted

		var otherWG sync.WaitGroup
		for idx := 1; idx < numThreads; idx++ {
			otherWG.Add(1)
			go func(k int) {
				defer otherWG.Done()
				f := fixtures[k]
				post := bbs.Post{
					ID:        uuid.New(),
					ThreadID:  f.thread.ID,
					ResNumber: resNum,
					Body:      "fast reply",
					CreatedAt: time.Now(),
				}
				if _, _, err := syncer.mirrorPostToMount(ctx, client, f.mount, f.board, f.thread, post, nil, "ja"); err != nil {
					b.Errorf("mirrorPostToMount[%d] failed: %v", k, err)
				}
			}(idx)
		}
		otherWG.Wait()

		if blockedDone.Load() {
			b.Fatal("unrelated threads waited on the 100ms blocked thread")
		}
		blockedWG.Wait()

		if got := syncer.threadEditLocks.Len(); got != 0 {
			b.Fatalf("expected threadEditLocks.Len() == 0, got %d", got)
		}
	}
}
