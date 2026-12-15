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
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/internal/bbs"
)

type failingCreatePostMirrorStore struct {
	bbs.Store
	failErr error
}

func (f *failingCreatePostMirrorStore) CreatePostMirror(_ context.Context, _ *bbs.PostMirror) error {
	return f.failErr
}

func TestSyncer_FanoutPost_OrdersConcurrentRepliesPerMountAndEvictsQueues(t *testing.T) {
	ctx := context.Background()
	store, svc := newInternalSyncerEnv(t)

	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{Scope: bbs.ScopeGlobal, Name: "OrderCat"})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeGlobal,
		Name:       "OrderBoard",
		Rules:      bbs.BoardRules{MaxRes: 1000}.Normalize(),
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}

	userID := snowflake.ID(51001)
	if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
		t.Fatalf("AcceptPolicy failed: %v", err)
	}

	guildA := snowflake.ID(52001)
	guildB := snowflake.ID(52002)
	for _, gid := range []snowflake.ID{guildA, guildB} {
		if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: gid, Enabled: true, ActorUserID: userID}); err != nil {
			t.Fatalf("SetupGuild(%d) failed: %v", gid, err)
		}
	}

	mountA := &bbs.BoardMount{ID: uuid.New(), BoardID: board.ID, GuildID: guildA, ChannelID: snowflake.ID(53001), Locale: "ja", IsForum: true, Active: true}
	mountB := &bbs.BoardMount{ID: uuid.New(), BoardID: board.ID, GuildID: guildB, ChannelID: snowflake.ID(53002), Locale: "ja", IsForum: true, Active: true}
	for _, m := range []*bbs.BoardMount{mountA, mountB} {
		if err := store.CreateBoardMount(ctx, m); err != nil {
			t.Fatalf("CreateBoardMount failed: %v", err)
		}
	}

	_, thread, op, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildA,
		UserID:  userID,
		Title:   "Concurrent Order Thread",
		RawBody: "OP body",
	})
	if err != nil {
		t.Fatalf("CreateThread failed: %v", err)
	}

	discordThreadA := snowflake.ID(54001)
	discordThreadB := snowflake.ID(54002)
	tmA := &bbs.ThreadMirror{ID: uuid.New(), ThreadID: thread.ID, BoardMountID: mountA.ID, GuildID: guildA, DiscordThreadID: discordThreadA, SyncedUpToRes: 1}
	tmB := &bbs.ThreadMirror{ID: uuid.New(), ThreadID: thread.ID, BoardMountID: mountB.ID, GuildID: guildB, DiscordThreadID: discordThreadB, SyncedUpToRes: 1}
	if err := store.CreateThreadAndPostMirror(ctx, tmA, &bbs.PostMirror{ID: uuid.New(), PostID: op.ID, ThreadID: thread.ID, ResNumber: 1, ThreadMirrorID: tmA.ID, GuildID: guildA, DiscordMessageID: snowflake.ID(55001)}); err != nil {
		t.Fatalf("CreateThreadAndPostMirror A failed: %v", err)
	}
	if err := store.CreateThreadAndPostMirror(ctx, tmB, &bbs.PostMirror{ID: uuid.New(), PostID: op.ID, ThreadID: thread.ID, ResNumber: 1, ThreadMirrorID: tmB.ID, GuildID: guildB, DiscordMessageID: snowflake.ID(55002)}); err != nil {
		t.Fatalf("CreateThreadAndPostMirror B failed: %v", err)
	}

	// Create posts 2..5 in storage using distinct users to satisfy per-user posting rate limits.
	posts := make(map[uint32]bbs.Post, 4)
	for i := uint32(2); i <= 5; i++ {
		posterID := snowflake.ID(51100 + i)
		if _, pErr := svc.AcceptPolicy(ctx, posterID); pErr != nil {
			t.Fatalf("AcceptPolicy(%d) failed: %v", posterID, pErr)
		}
		_, _, p, _, cErr := svc.CreatePost(ctx, bbs.CreatePostInput{
			ThreadID: thread.ID,
			GuildID:  guildA,
			UserID:   posterID,
			RawBody:  fmt.Sprintf("MARKERRES%d", i),
		})
		if cErr != nil {
			t.Fatalf("CreatePost(%d) failed: %v", i, cErr)
		}
		posts[p.ResNumber] = *p
	}

	var orderMu sync.Mutex
	orderByPath := make(map[string][]uint32)
	pathA := fmt.Sprintf("/channels/%d/messages", discordThreadA)
	pathB := fmt.Sprintf("/channels/%d/messages", discordThreadB)

	res2StartedA := make(chan struct{})
	res2StartedB := make(chan struct{})
	releaseRes2 := make(chan struct{})
	var nextMsgID atomic.Int64
	nextMsgID.Store(56000)

	client := newConcurrentMockBotClient(func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		rawBody, _ := io.ReadAll(req.Body)
		bodyStr := string(rawBody)

		var matchedRes uint32
		for r := uint32(2); r <= 5; r++ {
			if strings.Contains(bodyStr, fmt.Sprintf("MARKERRES%d", r)) {
				matchedRes = r
				break
			}
		}

		if req.Method == http.MethodPost && matchedRes == 2 {
			switch p {
			case pathA:
				close(res2StartedA)
				<-releaseRes2
			case pathB:
				close(res2StartedB)
				<-releaseRes2
			}
		}

		if req.Method == http.MethodPost && matchedRes > 0 {
			orderMu.Lock()
			orderByPath[p] = append(orderByPath[p], matchedRes)
			orderMu.Unlock()
		}

		id := snowflake.ID(nextMsgID.Add(1))
		return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": "1"}), nil
	})

	syncer := NewSyncer(svc)
	syncer.Debouncer = NewControlPanelDebouncerWithTimer(time.Second, func(_ time.Duration, _ func()) DebounceTimer {
		return noopDebounceTimer{}
	})

	// Launch res 2 first so both mounts are actively in-flight on res 2.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		syncer.FanoutPost(ctx, client, *board, *thread, posts[2], nil, discord.LocaleJapanese)
	}()

	select {
	case <-res2StartedA:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for res 2 on mount A")
	}
	select {
	case <-res2StartedB:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for res 2 on mount B")
	}

	// Enqueue res 5, 4, 3 out of order while res 2 is in flight.
	for _, r := range []uint32{5, 4, 3} {
		wg.Add(1)
		go func(post bbs.Post) {
			defer wg.Done()
			syncer.FanoutPost(ctx, client, *board, *thread, post, nil, discord.LocaleJapanese)
		}(posts[r])
	}

	// Wait until all 3 waiters (res 3, 4, 5) are queued on both mounts.
	deadline := time.Now().Add(2 * time.Second)
	for {
		syncer.postSyncMu.Lock()
		qA := syncer.postSyncQ[mountThreadKey{mountID: mountA.ID, threadID: thread.ID}]
		qB := syncer.postSyncQ[mountThreadKey{mountID: mountB.ID, threadID: thread.ID}]
		ready := qA != nil && len(qA.waiters) == 3 && qB != nil && len(qB.waiters) == 3
		syncer.postSyncMu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for out-of-order waiters to enqueue on both mounts")
		}
		time.Sleep(5 * time.Millisecond)
	}

	close(releaseRes2)
	wg.Wait()

	wantOrder := []uint32{2, 3, 4, 5}
	orderMu.Lock()
	gotA := slices.Clone(orderByPath[pathA])
	gotB := slices.Clone(orderByPath[pathB])
	orderMu.Unlock()

	if !slices.Equal(gotA, wantOrder) {
		t.Fatalf("mount A delivery order = %v, want %v", gotA, wantOrder)
	}
	if !slices.Equal(gotB, wantOrder) {
		t.Fatalf("mount B delivery order = %v, want %v", gotB, wantOrder)
	}

	// Verify watermarks advanced contiguously to 5 on both mounts and idle queues were evicted.
	for _, id := range []uuid.UUID{tmA.ID, tmB.ID} {
		reloaded, gErr := store.GetThreadMirror(ctx, id)
		if gErr != nil || reloaded.SyncedUpToRes != 5 {
			t.Fatalf("expected SyncedUpToRes == 5 for mirror %s, got %+v err=%v", id, reloaded, gErr)
		}
	}
	if got := syncer.postSyncQueueLen(); got != 0 {
		t.Fatalf("expected postSyncQueueLen() == 0 after drain, got %d", got)
	}
}

func TestSyncer_GapRecovery_FailedEarlierReplyKeepsWatermarkAndAvoidsDuplicates(t *testing.T) {
	ctx := context.Background()
	store, svc := newInternalSyncerEnv(t)
	fixtures := setupMirrorFixtures(t, store, svc, 1)
	f := fixtures[0]

	user2 := snowflake.ID(40102)
	user3 := snowflake.ID(40103)
	for _, uid := range []snowflake.ID{user2, user3} {
		if _, pErr := svc.AcceptPolicy(ctx, uid); pErr != nil {
			t.Fatalf("AcceptPolicy(%d) failed: %v", uid, pErr)
		}
	}
	_, _, post2, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: f.thread.ID,
		GuildID:  f.mount.GuildID,
		UserID:   user2,
		RawBody:  "REPLYTWOBODY",
	})
	if err != nil {
		t.Fatalf("CreatePost(2) failed: %v", err)
	}
	_, _, post3, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: f.thread.ID,
		GuildID:  f.mount.GuildID,
		UserID:   user3,
		RawBody:  "REPLYTHREEBODY",
	})
	if err != nil {
		t.Fatalf("CreatePost(3) failed: %v", err)
	}

	var failRes2 atomic.Bool
	failRes2.Store(true)
	var mu sync.Mutex
	sentCounts := make(map[string]int)
	var nextMsgID atomic.Int64
	nextMsgID.Store(61000)

	client := newConcurrentMockBotClient(func(req *http.Request) (*http.Response, error) {
		rawBody, _ := io.ReadAll(req.Body)
		bodyStr := string(rawBody)

		if req.Method == http.MethodPost {
			if strings.Contains(bodyStr, "REPLYTWOBODY") {
				if failRes2.Load() {
					return keyedLockJSONResp(http.StatusInternalServerError, map[string]any{"message": "transient discord outage"}), nil
				}
				mu.Lock()
				sentCounts["res2"]++
				mu.Unlock()
			} else if strings.Contains(bodyStr, "REPLYTHREEBODY") {
				mu.Lock()
				sentCounts["res3"]++
				mu.Unlock()
			}
		}
		id := snowflake.ID(nextMsgID.Add(1))
		return keyedLockJSONResp(http.StatusOK, map[string]any{"id": id.String(), "channel_id": f.discordThreadID.String()}), nil
	})

	syncer := NewSyncer(svc)
	syncer.Debouncer = NewControlPanelDebouncerWithTimer(time.Second, func(_ time.Duration, _ func()) DebounceTimer {
		return noopDebounceTimer{}
	})

	// 1. Reply 2 fails transiently, reply 3 succeeds.
	syncer.FanoutPost(ctx, client, f.board, f.thread, *post2, nil, discord.LocaleJapanese)
	syncer.FanoutPost(ctx, client, f.board, f.thread, *post3, nil, discord.LocaleJapanese)

	tm, err := store.GetThreadMirrorByMountAndThread(ctx, f.mount.ID, f.thread.ID)
	if err != nil {
		t.Fatalf("GetThreadMirrorByMountAndThread failed: %v", err)
	}
	if tm.SyncedUpToRes != 1 {
		t.Fatalf("expected SyncedUpToRes to stay at 1 after res 2 failed and res 3 succeeded, got %d", tm.SyncedUpToRes)
	}
	if pm3, pmErr := store.GetPostMirrorByPostAndGuild(ctx, post3.ID, f.mount.GuildID); pmErr != nil || pm3 == nil {
		t.Fatalf("expected res 3 PostMirror to be recorded, got %+v err=%v", pm3, pmErr)
	}

	// 2. Simulate resyncMountedBoards recovery: fetch posts after tm.SyncedUpToRes (1) -> [post2, post3].
	failRes2.Store(false)
	allPosts, err := store.ListPosts(ctx, f.thread.ID, 0, 10)
	if err != nil {
		t.Fatalf("ListPosts failed: %v", err)
	}
	for _, p := range allPosts {
		if p.ResNumber <= tm.SyncedUpToRes {
			continue
		}
		syncer.FanoutPost(ctx, client, f.board, f.thread, p, nil, discord.LocaleJapanese)
	}

	// 3. Verify res 2 was delivered once, res 3 was NOT duplicated, and watermark jumped contiguously to 3.
	mu.Lock()
	c2, c3 := sentCounts["res2"], sentCounts["res3"]
	mu.Unlock()
	if c2 != 1 {
		t.Fatalf("expected res 2 to be sent once during recovery, got %d", c2)
	}
	if c3 != 1 {
		t.Fatalf("expected res 3 not to be duplicated during recovery, got %d sends", c3)
	}

	tmAfter, err := store.GetThreadMirrorByMountAndThread(ctx, f.mount.ID, f.thread.ID)
	if err != nil {
		t.Fatalf("GetThreadMirrorByMountAndThread after recovery failed: %v", err)
	}
	if tmAfter.SyncedUpToRes != 3 {
		t.Fatalf("expected SyncedUpToRes to advance contiguously to 3 after recovery, got %d", tmAfter.SyncedUpToRes)
	}
}

func TestSyncer_MirrorPostToMount_CleansUpOrphanDiscordMessageOnCreatePostMirrorFailure(t *testing.T) {
	ctx := context.Background()
	store, svc := newInternalSyncerEnv(t)
	fixtures := setupMirrorFixtures(t, store, svc, 1)
	f := fixtures[0]

	userID := snowflake.ID(40001)
	_, _, post2, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: f.thread.ID,
		GuildID:  f.mount.GuildID,
		UserID:   userID,
		RawBody:  "ORPHAN_TEST_BODY",
	})
	if err != nil {
		t.Fatalf("CreatePost failed: %v", err)
	}

	// Inject a CreatePostMirror DB failure after setup.
	dbBoom := errors.New("simulated db write failure")
	svc.Store = &failingCreatePostMirrorStore{Store: store, failErr: dbBoom}

	const orphanMsgID = snowflake.ID(777888)
	var deletedPath atomic.Value
	client := newConcurrentMockBotClient(func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		switch req.Method {
		case http.MethodPost:
			return keyedLockJSONResp(http.StatusOK, map[string]any{
				"id":         orphanMsgID.String(),
				"channel_id": f.discordThreadID.String(),
			}), nil
		case http.MethodDelete:
			deletedPath.Store(p)
			return keyedLockJSONResp(http.StatusNoContent, nil), nil
		default:
			return keyedLockJSONResp(http.StatusOK, map[string]any{}), nil
		}
	})

	syncer := NewSyncer(svc)
	syncer.Debouncer = NewControlPanelDebouncerWithTimer(time.Second, func(_ time.Duration, _ func()) DebounceTimer {
		return noopDebounceTimer{}
	})

	_, _, mirrorErr := syncer.mirrorPostToMount(ctx, client, f.mount, f.board, f.thread, *post2, nil, discord.LocaleJapanese)
	if !errors.Is(mirrorErr, dbBoom) {
		t.Fatalf("expected dbBoom error, got %v", mirrorErr)
	}

	wantDeletePath := fmt.Sprintf("/channels/%d/messages/%d", f.discordThreadID, orphanMsgID)
	gotDeletePath, _ := deletedPath.Load().(string)
	if gotDeletePath != wantDeletePath {
		t.Fatalf("expected orphan DELETE %q, got %q", wantDeletePath, gotDeletePath)
	}

	tm, err := store.GetThreadMirrorByMountAndThread(ctx, f.mount.ID, f.thread.ID)
	if err != nil {
		t.Fatalf("GetThreadMirrorByMountAndThread failed: %v", err)
	}
	if tm.SyncedUpToRes != 1 {
		t.Fatalf("expected SyncedUpToRes to remain 1 after CreatePostMirror failure, got %d", tm.SyncedUpToRes)
	}
}

func TestSyncer_PublishPost_PreservesSourceReturnValuesAndBackwardRefEdits(t *testing.T) {
	ctx := context.Background()
	store, svc := newInternalSyncerEnv(t)
	fixtures := setupMirrorFixtures(t, store, svc, 1)
	f := fixtures[0]

	userID := snowflake.ID(40001)
	if err := store.SavePostReferences(ctx, []bbs.PostReference{{ThreadID: f.thread.ID, FromRes: 1, ToRes: 2}}); err != nil {
		t.Fatalf("SavePostReferences failed: %v", err)
	}
	_, _, post2, backRefs, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: f.thread.ID,
		GuildID:  f.mount.GuildID,
		UserID:   userID,
		RawBody:  ">>1 anchor reply",
	})
	if err != nil {
		t.Fatalf("CreatePost failed: %v", err)
	}
	if !slices.Equal(backRefs, []uint32{1}) {
		t.Fatalf("expected backwardRefs [1], got %v", backRefs)
	}

	const sentMsgID = snowflake.ID(888999)
	anchorUpdated := make(chan string, 1)
	client := newConcurrentMockBotClient(func(req *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(req.URL.Path, "/api/v10")
		switch req.Method {
		case http.MethodPost:
			return keyedLockJSONResp(http.StatusOK, map[string]any{
				"id":         sentMsgID.String(),
				"channel_id": f.discordThreadID.String(),
			}), nil
		case http.MethodPatch:
			if strings.Contains(p, "/messages/") {
				select {
				case anchorUpdated <- p:
				default:
				}
			}
			return keyedLockJSONResp(http.StatusOK, map[string]any{
				"id":         "400000",
				"channel_id": f.discordThreadID.String(),
			}), nil
		default:
			return keyedLockJSONResp(http.StatusOK, map[string]any{}), nil
		}
	})

	syncer := NewSyncer(svc)
	syncer.Debouncer = NewControlPanelDebouncerWithTimer(time.Second, func(_ time.Duration, _ func()) DebounceTimer {
		return noopDebounceTimer{}
	})

	gotThreadID, gotMsgID, err := syncer.PublishPost(ctx, client, f.mount.ID, f.board, f.thread, *post2, backRefs, discord.LocaleJapanese)
	if err != nil {
		t.Fatalf("PublishPost failed: %v", err)
	}
	if gotThreadID != f.discordThreadID || gotMsgID != sentMsgID {
		t.Fatalf("PublishPost returned (%d, %d), want (%d, %d)", gotThreadID, gotMsgID, f.discordThreadID, sentMsgID)
	}

	select {
	case patchPath := <-anchorUpdated:
		wantPatch := fmt.Sprintf("/channels/%d/messages/%d", f.discordThreadID, 400000)
		if patchPath != wantPatch {
			t.Fatalf("expected anchor PATCH %q, got %q", wantPatch, patchPath)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for backwardRefs anchor update")
	}
}

func TestSyncer_AcquirePostSyncTurn_ContextCancelDoesNotBlockNextWaiter(t *testing.T) {
	_, svc := newInternalSyncerEnv(t)
	syncer := NewSyncer(svc)
	key := mountThreadKey{mountID: uuid.New(), threadID: uuid.New()}

	release1, err := syncer.acquirePostSyncTurn(context.Background(), key, 1)
	if err != nil {
		t.Fatalf("acquire 1 failed: %v", err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, aErr := syncer.acquirePostSyncTurn(cancelCtx, key, 2)
		errCh <- aErr
	}()

	got3 := make(chan func(), 1)
	go func() {
		rel, aErr := syncer.acquirePostSyncTurn(context.Background(), key, 3)
		if aErr != nil {
			t.Errorf("acquire 3 failed: %v", aErr)
			return
		}
		got3 <- rel
	}()

	// Wait for both waiters to enqueue.
	deadline := time.Now().Add(time.Second)
	for {
		syncer.postSyncMu.Lock()
		q := syncer.postSyncQ[key]
		ready := q != nil && len(q.waiters) == 2
		syncer.postSyncMu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for waiters to enqueue")
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	release1()
	select {
	case release3 := <-got3:
		release3()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter 3 after waiter 2 canceled")
	}

	if got := syncer.postSyncQueueLen(); got != 0 {
		t.Fatalf("expected postSyncQueueLen() == 0, got %d", got)
	}
}
