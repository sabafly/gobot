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

package gormstore_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
)

func openTestService(t *testing.T) (*gormstore.Provider, *bbs.Service) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("AutoMigrate failed: %v", err)
	}

	store := gormstore.New(db)
	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	svc := bbs.NewService(
		reg,
		store,
		bbs.NewIdentityGenerator([]byte("sqlite-test-secret")),
		bbs.NewPolicyManager(bbs.PolicyConfig{Version: "2026-11-25"}),
		[]snowflake.ID{snowflake.ID(9999)},
	)
	return store, svc
}

func TestGormStore_CRUD_Concurrency_Archive_Abone_Ban(t *testing.T) {
	ctx := context.Background()
	store, svc := openTestService(t)

	guildID := snowflake.ID(10001)
	adminID := snowflake.ID(20001)
	userA := snowflake.ID(30001)
	userB := snowflake.ID(30002)

	// Opt-in enforcement
	if _, err := svc.EnsureGuildEnabled(ctx, guildID); !errors.Is(err, bbs.ErrGuildNotEnabled) {
		t.Fatalf("expected ErrGuildNotEnabled, got %v", err)
	}
	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: adminID}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}

	// Category & Board (MaxRes = 12 for archive test)
	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope:   bbs.ScopeLocal,
		GuildID: &guildID,
		Slug:    "zatsudan",
		Name:    "雑談カテゴリ",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeLocal,
		GuildID:    &guildID,
		Slug:       "nanJ",
		Name:       "なんでも実況",
		Rules: bbs.BoardRules{
			DefaultName: "風吹けば名無し",
			MaxRes:      12,
		},
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}

	// Consent enforcement
	if _, _, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildID,
		UserID:  userA,
		Title:   "テストスレ",
		RawBody: "1レス目",
	}); !errors.Is(err, bbs.ErrConsentRequired) {
		t.Fatalf("expected ErrConsentRequired, got %v", err)
	}

	if _, err := svc.AcceptPolicy(ctx, userA); err != nil {
		t.Fatalf("AcceptPolicy A failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userB); err != nil {
		t.Fatalf("AcceptPolicy B failed: %v", err)
	}

	_, thread, firstPost, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildID,
		UserID:  userA,
		Title:   "テストスレ",
		RawBody: ">>1 テスト",
	})
	if err != nil {
		t.Fatalf("CreateThread failed: %v", err)
	}
	if firstPost.ResNumber != 1 {
		t.Fatalf("expected first post res 1, got %+v", firstPost)
	}

	// Concurrent CreatePost directly via provider (bypassing per-user cooldown)
	const workers = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := userB
			if idx%2 == 0 {
				uid = snowflake.ID(40000 + idx)
			}
			_, _, err := store.CreatePost(ctx, bbs.CreatePostRecord{
				ThreadID:     thread.ID,
				Name:         "風吹けば名無し",
				AnonID:       "anon1234",
				PosterHash:   fmt.Sprintf("hash%d", idx),
				Body:         fmt.Sprintf("並行レス %d >>1", idx),
				AuthorUserID: uid,
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent CreatePost failed: %v", err)
	}

	posts, err := svc.ListPosts(ctx, thread.ID, 0, 50)
	if err != nil {
		t.Fatalf("ListPosts failed: %v", err)
	}
	if len(posts) != 11 {
		t.Fatalf("expected 11 posts, got %d", len(posts))
	}
	for i, p := range posts {
		if p.ResNumber != uint32(i+1) {
			t.Fatalf("expected contiguous ResNumber %d, got %d", i+1, p.ResNumber)
		}
	}

	// Unconditional bump check: replying always updates BumpedAt even at MaxRes.
	updatedTh, err := svc.GetThread(ctx, thread.ID)
	if err != nil {
		t.Fatalf("GetThread failed: %v", err)
	}
	prevBump := updatedTh.BumpedAt
	time.Sleep(10 * time.Millisecond)

	// 12th post hits MaxRes=12 -> archives thread and updates BumpedAt.
	finalPost, archivedTh, err := store.CreatePost(ctx, bbs.CreatePostRecord{
		ThreadID:     thread.ID,
		Name:         "風吹けば名無し",
		AnonID:       "anonfinal",
		PosterHash:   "finalhash",
		Body:         "12到達で自動アーカイブ",
		AuthorUserID: userB,
	})
	if err != nil {
		t.Fatalf("12th CreatePost failed: %v", err)
	}
	if finalPost.ResNumber != 12 {
		t.Fatalf("expected res 12, got %d", finalPost.ResNumber)
	}
	if archivedTh.Status != bbs.ThreadStatusArchived {
		t.Fatalf("expected archived status at MaxRes=12, got %s", archivedTh.Status)
	}
	if !archivedTh.BumpedAt.After(prevBump) {
		t.Fatalf("reply must update BumpedAt: prev=%v, now=%v", prevBump, archivedTh.BumpedAt)
	}

	// Abone preserves res number
	aboned, err := svc.AbonePostLocal(ctx, guildID, posts[2].ID, "荒らし")
	if err != nil {
		t.Fatalf("AbonePostLocal failed: %v", err)
	}
	if !aboned.Abone || aboned.ResNumber != 3 {
		t.Fatalf("expected abone preserving res 3, got %+v", aboned)
	}

	// Local ban blocks userA while preserving anonymity in DTOs
	if _, err := svc.BanLocal(ctx, guildID, adminID, firstPost.PosterHash, "連投", nil); err != nil {
		t.Fatalf("BanLocal failed: %v", err)
	}
	if _, _, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildID,
		UserID:  userA,
		Title:   "BAN後スレ",
		RawBody: "書けないはず",
	}); !errors.Is(err, bbs.ErrBanned) {
		t.Fatalf("expected ErrBanned, got %v", err)
	}

	// Report & operator audit
	rep, err := svc.CreateReport(ctx, guildID, userB, firstPost.ID, "テスト通報")
	if err != nil {
		t.Fatalf("CreateReport failed: %v", err)
	}
	if _, _, err := svc.InspectReportForOperator(ctx, userA, rep.ID); !errors.Is(err, bbs.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-operator, got %v", err)
	}
	_, audit, err := svc.InspectReportForOperator(ctx, snowflake.ID(9999), rep.ID)
	if err != nil {
		t.Fatalf("InspectReportForOperator failed: %v", err)
	}
	if audit.AuthorUserID != userA {
		t.Fatalf("expected audit AuthorUserID %d, got %d", userA, audit.AuthorUserID)
	}
}

func TestGormStore_PR224ReviewRegressionFixes(t *testing.T) {
	ctx := context.Background()
	store, svc := openTestService(t)

	guildA := snowflake.ID(11001)
	guildB := snowflake.ID(11002)
	adminID := snowflake.ID(22001)
	userID := snowflake.ID(33001)

	// 1. DefaultUseForum=false and IsForum=false / Active=false must persist accurately (no GORM default:true override).
	falseVal := false
	cfgA, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{
		GuildID:         guildA,
		Enabled:         true,
		ActorUserID:     adminID,
		DefaultUseForum: &falseVal,
	})
	if err != nil {
		t.Fatalf("SetupGuild A failed: %v", err)
	}
	if cfgA.DefaultUseForum {
		t.Fatal("expected initial DefaultUseForum=false to persist")
	}
	reloadedCfg, err := store.GetGuildConfig(ctx, guildA)
	if err != nil || reloadedCfg.DefaultUseForum {
		t.Fatalf("expected reloaded DefaultUseForum=false, got %+v, err=%v", reloadedCfg, err)
	}

	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildB, Enabled: true, ActorUserID: adminID}); err != nil {
		t.Fatalf("SetupGuild B failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
		t.Fatalf("AcceptPolicy failed: %v", err)
	}

	catB, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{Scope: bbs.ScopeLocal, GuildID: &guildB, Name: "Bカテゴリ"})
	if err != nil {
		t.Fatalf("CreateCategory B failed: %v", err)
	}
	boardB, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{CategoryID: catB.ID, Scope: bbs.ScopeLocal, GuildID: &guildB, Name: "Bローカル板"})
	if err != nil {
		t.Fatalf("CreateBoard B failed: %v", err)
	}

	// Inactive/non-forum mount persistence check
	mountID := uuid.New()
	if err := store.CreateBoardMount(ctx, &bbs.BoardMount{
		ID:        mountID,
		BoardID:   boardB.ID,
		GuildID:   guildB,
		ChannelID: snowflake.ID(555001),
		IsForum:   false,
		Active:    false,
	}); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}
	gotMount, err := store.GetBoardMount(ctx, mountID)
	if err != nil {
		t.Fatalf("GetBoardMount failed: %v", err)
	}
	if gotMount.IsForum || gotMount.Active {
		t.Fatalf("expected IsForum=false and Active=false to persist, got %+v", gotMount)
	}

	// 2. Partial UpdateBoard must preserve Locked=true when only Name is updated, and unlock on Locked=false.
	lockedTrue := true
	if _, err := svc.UpdateBoard(ctx, boardB.ID, bbs.UpdateBoardInput{Locked: &lockedTrue}); err != nil {
		t.Fatalf("lock board failed: %v", err)
	}
	newName := "B更新後"
	renamed, err := svc.UpdateBoard(ctx, boardB.ID, bbs.UpdateBoardInput{Name: &newName})
	if err != nil || !renamed.Locked || renamed.Name != newName {
		t.Fatalf("expected Locked=true preserved on partial rename, got %+v, err=%v", renamed, err)
	}
	lockedFalse := false
	unlocked, err := svc.UpdateBoard(ctx, boardB.ID, bbs.UpdateBoardInput{Locked: &lockedFalse})
	if err != nil || unlocked.Locked {
		t.Fatalf("expected Locked=false after explicit unlock, got %+v, err=%v", unlocked, err)
	}

	// 3. Cross-guild local board ownership checks on CreateThread, CreatePost, and CreateReport.
	if _, _, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: boardB.ID,
		GuildID: guildA,
		UserID:  userID,
		Title:   "越境スレ",
		RawBody: "本文",
	}); !errors.Is(err, bbs.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on cross-guild CreateThread, got %v", err)
	}

	_, thB, opB, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: boardB.ID,
		GuildID: guildB,
		UserID:  userID,
		Title:   "B専用スレ",
		RawBody: "OP本文 >>2",
	})
	if err != nil {
		t.Fatalf("CreateThread B failed: %v", err)
	}

	if _, _, _, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: thB.ID,
		GuildID:  guildA,
		UserID:   userID,
		RawBody:  "越境レス",
	}); !errors.Is(err, bbs.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on cross-guild CreatePost, got %v", err)
	}
	if _, err := svc.CreateReport(ctx, guildA, userID, opB.ID, "越境通報"); !errors.Is(err, bbs.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on cross-guild CreateReport, got %v", err)
	}

	// 4. Atomic CreateThreadAndPostMirror & monotonic AdvanceThreadMirrorSync
	tm := &bbs.ThreadMirror{
		ID:              uuid.New(),
		ThreadID:        thB.ID,
		BoardMountID:    mountID,
		GuildID:         guildB,
		DiscordThreadID: snowflake.ID(777001),
		SyncedUpToRes:   1,
	}
	pm := &bbs.PostMirror{
		ID:               uuid.New(),
		PostID:           opB.ID,
		ThreadMirrorID:   tm.ID,
		GuildID:          guildB,
		DiscordMessageID: snowflake.ID(888001),
	}
	if err := store.CreateThreadAndPostMirror(ctx, tm, pm); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}
	if err := store.AdvanceThreadMirrorSync(ctx, tm.ID, 10); err != nil {
		t.Fatalf("AdvanceThreadMirrorSync(10) failed: %v", err)
	}
	if err := store.AdvanceThreadMirrorSync(ctx, tm.ID, 5); err != nil {
		t.Fatalf("AdvanceThreadMirrorSync(5) failed: %v", err)
	}
	ctrlID := snowflake.ID(999111)
	if err := store.UpdateThreadMirrorControl(ctx, tm.ID, &ctrlID); err != nil {
		t.Fatalf("UpdateThreadMirrorControl failed: %v", err)
	}
	reloadedTM, err := store.GetThreadMirror(ctx, tm.ID)
	if err != nil || reloadedTM.SyncedUpToRes != 10 || reloadedTM.ControlMessageID == nil || *reloadedTM.ControlMessageID != ctrlID {
		t.Fatalf("unexpected mirror state after monotonic sync & control update: %+v, err=%v", reloadedTM, err)
	}

	// 5. Watch & reference cleanup on DeleteBoard + ArchiveThread preserves ResCount
	if err := store.SavePostReferences(ctx, []bbs.PostReference{{ThreadID: thB.ID, FromRes: 2, ToRes: 1}}); err != nil {
		t.Fatalf("SavePostReferences failed: %v", err)
	}
	if err := store.SaveThreadWatch(ctx, &bbs.ThreadWatch{ThreadID: thB.ID, UserID: userID, Locale: "ja"}); err != nil {
		t.Fatalf("SaveThreadWatch failed: %v", err)
	}
	if _, _, err := store.CreatePost(ctx, bbs.CreatePostRecord{
		ThreadID:     thB.ID,
		Name:         "名無し",
		PosterHash:   "h1",
		Body:         "2レス目",
		AuthorUserID: userID,
	}); err != nil {
		t.Fatalf("CreatePost failed: %v", err)
	}
	archivedTh, err := store.ArchiveThread(ctx, thB.ID)
	if err != nil || archivedTh.ResCount != 2 {
		t.Fatalf("expected ArchiveThread to preserve ResCount=2, got %+v, err=%v", archivedTh, err)
	}

	if err := svc.DeleteBoard(ctx, boardB.ID); err != nil {
		t.Fatalf("DeleteBoard failed: %v", err)
	}
	refs, err := store.ListReferencingRes(ctx, thB.ID, 1)
	if err != nil || len(refs) != 0 {
		t.Fatalf("expected post references deleted with board, got %v, err=%v", refs, err)
	}
	watches, err := store.ListThreadWatches(ctx, thB.ID)
	if err != nil || len(watches) != 0 {
		t.Fatalf("expected thread watches deleted with board, got %v, err=%v", watches, err)
	}

	// 6. Persisted fallback system secret
	sec1 := []byte("first-generated-secret-32-bytes!!")
	sec2 := []byte("second-different-secret-ignored!!")
	got1, err := store.GetOrCreateSystemSecret(ctx, "default_hmac_secret", sec1)
	if err != nil || !bytes.Equal(got1, sec1) {
		t.Fatalf("expected first secret persisted, got %x, err=%v", got1, err)
	}
	got2, err := store.GetOrCreateSystemSecret(ctx, "default_hmac_secret", sec2)
	if err != nil || !bytes.Equal(got2, sec1) {
		t.Fatalf("expected original persisted secret on subsequent boot, got %x, err=%v", got2, err)
	}

	// 7. DatOchiDisabled (-1) preserved across Normalize, CreateBoard/Thread, and excluded from ListStaleThreads
	disabledBoard, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: catB.ID,
		Scope:      bbs.ScopeLocal,
		GuildID:    &guildB,
		Name:       "落ちない板",
		Rules: bbs.BoardRules{
			DefaultName:        "名無し",
			MaxRes:             1000,
			DatOchiIdleHours:   bbs.DatOchiDisabled,
			DatOchiLowResHours: bbs.DatOchiDisabled,
		},
	})
	if err != nil {
		t.Fatalf("CreateBoard with DatOchiDisabled failed: %v", err)
	}
	if disabledBoard.Rules.DatOchiIdleHours != bbs.DatOchiDisabled || disabledBoard.Rules.DatOchiLowResHours != bbs.DatOchiDisabled {
		t.Fatalf("expected DatOchiDisabled preserved, got %+v", disabledBoard.Rules)
	}
	userDisabled := snowflake.ID(33002)
	if _, err := svc.AcceptPolicy(ctx, userDisabled); err != nil {
		t.Fatalf("AcceptPolicy userDisabled failed: %v", err)
	}
	_, disabledTh, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: disabledBoard.ID,
		GuildID: guildB,
		UserID:  userDisabled,
		Title:   "永久スレッド",
		RawBody: "落ちないはず",
	})
	if err != nil {
		t.Fatalf("CreateThread on DatOchiDisabled board failed: %v", err)
	}
	staleFarFuture, err := store.ListStaleThreads(ctx, time.Now().Add(365*24*time.Hour))
	if err != nil {
		t.Fatalf("ListStaleThreads failed: %v", err)
	}
	for _, st := range staleFarFuture {
		if st.ID == disabledTh.ID {
			t.Fatal("DatOchiDisabled thread must never be returned as stale")
		}
	}

	// 8. UpdateBoardMountControl only updates active=true mounts and does not overwrite concurrent active=false
	activeMountID := uuid.New()
	if err := store.CreateBoardMount(ctx, &bbs.BoardMount{
		ID:        activeMountID,
		BoardID:   disabledBoard.ID,
		GuildID:   guildB,
		ChannelID: snowflake.ID(555002),
		Active:    true,
	}); err != nil {
		t.Fatalf("CreateBoardMount active failed: %v", err)
	}
	ctrlMsg := snowflake.ID(666001)
	ok, err := store.UpdateBoardMountControl(ctx, activeMountID, &ctrlMsg)
	if err != nil || !ok {
		t.Fatalf("expected UpdateBoardMountControl on active mount to succeed, ok=%v err=%v", ok, err)
	}
	if err := store.DeactivateBoardMount(ctx, activeMountID); err != nil {
		t.Fatalf("DeactivateBoardMount failed: %v", err)
	}
	ctrlMsg2 := snowflake.ID(666002)
	ok, err = store.UpdateBoardMountControl(ctx, activeMountID, &ctrlMsg2)
	if err != nil || ok {
		t.Fatalf("expected UpdateBoardMountControl on inactive mount to return false without reactivating, ok=%v err=%v", ok, err)
	}
	reloadedMount, err := store.GetBoardMount(ctx, activeMountID)
	if err != nil || reloadedMount.Active || (reloadedMount.ControlMessageID != nil && *reloadedMount.ControlMessageID == ctrlMsg2) {
		t.Fatalf("inactive mount state unexpectedly overwritten: %+v, err=%v", reloadedMount, err)
	}

	// 9. ListBans filters out expired bans before applying Limit
	nowBan := time.Now()
	expiredAt := nowBan.Add(-1 * time.Hour)
	futureAt := nowBan.Add(1 * time.Hour)
	if err := store.CreateBan(ctx, &bbs.Ban{
		Scope:      bbs.ScopeGlobal,
		PosterHash: "expired_hash",
		Reason:     "expired",
		CreatedBy:  adminID,
		ExpiresAt:  &expiredAt,
		CreatedAt:  nowBan.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateBan expired failed: %v", err)
	}
	if err := store.CreateBan(ctx, &bbs.Ban{
		Scope:      bbs.ScopeGlobal,
		PosterHash: "active_hash",
		Reason:     "active",
		CreatedBy:  adminID,
		ExpiresAt:  &futureAt,
		CreatedAt:  nowBan.Add(-3 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateBan active failed: %v", err)
	}
	listedBans, err := store.ListBans(ctx, bbs.BanFilter{Limit: 1, Now: nowBan})
	if err != nil || len(listedBans) != 1 || listedBans[0].PosterHash != "active_hash" {
		t.Fatalf("expected ListBans(Limit=1) to return active_hash rather than expired ban, got %+v, err=%v", listedBans, err)
	}

	// 10. CreateThread/CreatePost reject ClearFormat-expanded body exceeding MaxEscapedBodyRunes & preserve MaxNameRunes
	userEscaped := snowflake.ID(33003)
	userNameTest := snowflake.ID(33005)
	for _, uid := range []snowflake.ID{userEscaped, userNameTest} {
		if _, err := svc.AcceptPolicy(ctx, uid); err != nil {
			t.Fatalf("AcceptPolicy %d failed: %v", uid, err)
		}
	}
	escapedOver := strings.Repeat("*", 1200) // 1200 raw <= 1800, 2400 escaped > 2200
	if _, _, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: disabledBoard.ID,
		GuildID: guildB,
		UserID:  userEscaped,
		Title:   "エスケープ超過スレ",
		RawBody: escapedOver,
	}); !errors.Is(err, bbs.ErrFormattedBodyTooLong) {
		t.Fatalf("expected ErrFormattedBodyTooLong, got %v", err)
	}
	_, _, longReply, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: disabledTh.ID,
		GuildID:  guildB,
		UserID:   userNameTest,
		RawName:  strings.Repeat("な", bbs.MaxNameRunes),
		RawBody:  "テスト>>1",
	})
	if err != nil || longReply.Name != strings.Repeat("な", bbs.MaxNameRunes) {
		t.Fatalf("expected 48-rune name reply to succeed, got %+v, err=%v", longReply, err)
	}

	// 11. ClearFormat-empty body/title (e.g. U+EFFD/U+EFFF only) rejected before DB write
	for i, emptyBody := range []string{"\uEFFD", "\uEFFF", "\uEFFD \uEFFF"} {
		uid := snowflake.ID(33010 + i)
		if _, err := svc.AcceptPolicy(ctx, uid); err != nil {
			t.Fatalf("AcceptPolicy %d failed: %v", uid, err)
		}
		if _, _, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
			BoardID: disabledBoard.ID,
			GuildID: guildB,
			UserID:  uid,
			Title:   "有効なスレタイ",
			RawBody: emptyBody,
		}); !errors.Is(err, bbs.ErrInvalidBodyLength) {
			t.Fatalf("expected ErrInvalidBodyLength on CreateThread(%q), got %v", emptyBody, err)
		}
		if _, _, _, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
			ThreadID: disabledTh.ID,
			GuildID:  guildB,
			UserID:   uid,
			RawBody:  emptyBody,
		}); !errors.Is(err, bbs.ErrInvalidBodyLength) {
			t.Fatalf("expected ErrInvalidBodyLength on CreatePost(%q), got %v", emptyBody, err)
		}
	}
	if _, _, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: disabledBoard.ID,
		GuildID: guildB,
		UserID:  snowflake.ID(33010),
		Title:   "\uEFFD",
		RawBody: "本文あり",
	}); !errors.Is(err, bbs.ErrInvalidTitleLength) {
		t.Fatalf("expected ErrInvalidTitleLength on U+EFFD-only title, got %v", err)
	}

	// 12. GetBan and Report.BanID round-trip persistence
	banRow := &bbs.Ban{
		Scope:      bbs.ScopeGlobal,
		PosterHash: "rep_ban_hash",
		Reason:     "spam",
		CreatedBy:  adminID,
		CreatedAt:  time.Now(),
	}
	if err := store.CreateBan(ctx, banRow); err != nil {
		t.Fatalf("CreateBan for report failed: %v", err)
	}
	gotBan, err := store.GetBan(ctx, banRow.ID)
	if err != nil || gotBan.ID != banRow.ID {
		t.Fatalf("GetBan failed: %+v, err=%v", gotBan, err)
	}
	rep, err := svc.CreateReport(ctx, guildB, userNameTest, longReply.ID, "spam report")
	if err != nil {
		t.Fatalf("CreateReport failed: %v", err)
	}
	rep.BanID = &banRow.ID
	if err := store.UpdateReport(ctx, rep); err != nil {
		t.Fatalf("UpdateReport BanID failed: %v", err)
	}
	gotRep, err := store.GetReport(ctx, rep.ID)
	if err != nil || gotRep.BanID == nil || *gotRep.BanID != banRow.ID {
		t.Fatalf("expected persisted BanID %v on report, got %+v, err=%v", banRow.ID, gotRep, err)
	}
}

func TestServiceCapPersistenceAndSanitization(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("automigrate failed: %v", err)
	}

	store := gormstore.New(db)
	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	idGen := bbs.NewIdentityGenerator([]byte("cap-test-hmac-secret"))
	pm := bbs.NewPolicyManager(bbs.PolicyConfig{Version: "v1"})

	opUser := snowflake.ID(70001)
	capUser := snowflake.ID(70002)
	normalUser := snowflake.ID(70003)
	guildID := snowflake.ID(88801)

	svc := bbs.NewService(reg, store, idGen, pm, []snowflake.ID{opUser})
	if err := svc.SetAdminCaps([]bbs.CapDefinition{
		{ID: "admin", Name: "管理人", Description: "運営", GrantOperators: true, Users: []snowflake.ID{capUser}},
		{ID: "mod", Name: "監視員", GrantOperators: false, Users: []snowflake.ID{capUser}},
	}); err != nil {
		t.Fatalf("SetAdminCaps failed: %v", err)
	}

	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: opUser}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}
	for _, uid := range []snowflake.ID{opUser, capUser, normalUser} {
		if _, err := svc.AcceptPolicy(ctx, uid); err != nil {
			t.Fatalf("AcceptPolicy %d failed: %v", uid, err)
		}
	}

	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope: bbs.ScopeLocal, GuildID: &guildID, Slug: "capcat", Name: "Cap Category",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeLocal,
		GuildID:    &guildID,
		Slug:       "capboard",
		Name:       "Cap Board",
		Rules:      bbs.BoardRules{DefaultName: "偽◆名★子", HideID: false, SLIP: bbs.SLIPVVVVV},
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}
	if board.Rules.DefaultName != "偽◇名☆子" {
		t.Fatalf("expected CreateBoard to sanitize DefaultName, got %q", board.Rules.DefaultName)
	}
	updatedName := "更新◆板★名"
	board, err = svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{DefaultName: &updatedName})
	if err != nil || board.Rules.DefaultName != "更新◇板☆名" {
		t.Fatalf("expected UpdateBoard to sanitize DefaultName, got %+v, err=%v", board, err)
	}

	// ListAvailableCaps authorization checks
	if got := svc.ListAvailableCaps(ctx, opUser, board.ID); len(got) != 1 || got[0].ID != "admin" {
		t.Fatalf("expected operator caps [admin], got %+v", got)
	}
	if got := svc.ListAvailableCaps(ctx, capUser, board.ID); len(got) != 2 || got[0].ID != "admin" || got[1].ID != "mod" {
		t.Fatalf("expected capUser caps [admin, mod], got %+v", got)
	}
	if got := svc.ListAvailableCaps(ctx, normalUser, board.ID); len(got) != 0 {
		t.Fatalf("expected normalUser to have 0 caps, got %+v", got)
	}

	// Unauthorized / unknown CapID rejected with ErrCapNotAuthorized
	for _, badCap := range []string{"admin", "unknown_cap"} {
		if _, _, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
			BoardID: board.ID, GuildID: guildID, UserID: normalUser,
			Title: "不正キャップ", CapID: badCap, RawBody: "テスト",
		}); !errors.Is(err, bbs.ErrCapNotAuthorized) {
			t.Fatalf("expected ErrCapNotAuthorized on CreateThread(cap=%q), got %v", badCap, err)
		}
	}

	// Authorized Cap: persists Post.Cap, hides AnonID & SlipText, and bypasses thread & post rate limits
	_, th1, p1, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID, GuildID: guildID, UserID: opUser,
		Title: "運営告知スレ1", RawName: "", CapID: "admin", RawBody: "第一告知",
	})
	if err != nil {
		t.Fatalf("CreateThread #1 with cap failed: %v", err)
	}
	if p1.Cap != "管理人" || p1.Name != "" || p1.AnonID != "" || p1.SlipText != "" {
		t.Fatalf("unexpected cap first post: %+v", p1)
	}
	// Immediate 2nd CreateThread succeeds (rate limit bypassed)
	_, _, p2, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID, GuildID: guildID, UserID: opUser,
		Title: "運営告知スレ2", RawName: "運営担当 !id:on", CapID: "admin", RawBody: "連続告知",
	})
	if err != nil {
		t.Fatalf("rapid CreateThread #2 with cap must bypass rate limit: %v", err)
	}
	if p2.Cap != "管理人" || p2.Name != "運営担当" || p2.AnonID != "" || p2.SlipText != "" {
		t.Fatalf("unexpected second cap post: %+v", p2)
	}

	// Rapid replies with cap also persist Cap, hide ID, and bypass post rate limit
	for i := range 3 {
		_, _, reply, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
			ThreadID: th1.ID, GuildID: guildID, UserID: capUser,
			RawName: "", CapID: "mod", RawBody: fmt.Sprintf("監視レス %d", i+1),
		})
		if err != nil {
			t.Fatalf("rapid CreatePost #%d with cap failed: %v", i, err)
		}
		if reply.Cap != "監視員" || reply.AnonID != "" || reply.SlipText != "" {
			t.Fatalf("unexpected cap reply: %+v", reply)
		}
	}

	// Unauthorized CapID on CreatePost rejected cleanly
	if _, _, _, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: th1.ID, GuildID: guildID, UserID: normalUser,
		CapID: "mod", RawBody: "なりすまし",
	}); !errors.Is(err, bbs.ErrCapNotAuthorized) {
		t.Fatalf("expected ErrCapNotAuthorized on CreatePost, got %v", err)
	}

	// Reload from DB to verify Cap field round-trips through GORM
	persisted, err := svc.ListPosts(ctx, th1.ID, 0, 10)
	if err != nil || len(persisted) != 4 || persisted[0].Cap != "管理人" || persisted[1].Cap != "監視員" {
		t.Fatalf("expected persisted Cap fields from DB, got %+v, err=%v", persisted, err)
	}
}

func TestUpdateBoard_SLIPAndPartialFields(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("automigrate failed: %v", err)
	}
	if !db.Migrator().HasColumn(&gormstore.BBSBoard{}, "slip_level") {
		t.Fatal("expected bbs_boards table to have slip_level column")
	}
	if !db.Migrator().HasColumn(&gormstore.BBSThread{}, "slip_level") {
		t.Fatal("expected bbs_threads table to have slip_level column")
	}

	store := gormstore.New(db)
	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	idGen := bbs.NewIdentityGenerator([]byte("slip-test-secret"))
	pm := bbs.NewPolicyManager(bbs.PolicyConfig{Version: "v1"})
	opUser := snowflake.ID(77001)
	guildID := snowflake.ID(77100)
	svc := bbs.NewService(reg, store, idGen, pm, []snowflake.ID{opUser})

	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: opUser}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}
	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope: bbs.ScopeLocal, GuildID: &guildID, Slug: "slipcat", Name: "SLIP Cat",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeLocal,
		GuildID:    &guildID,
		Slug:       "slipboard",
		Name:       "SLIP Board",
		Rules:      bbs.BoardRules{DefaultName: "初期名無し", HideID: true, SLIP: bbs.SLIPNone},
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}
	lockedTrue := true
	if _, err := svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{Locked: &lockedTrue}); err != nil {
		t.Fatalf("lock board failed: %v", err)
	}

	// Update SLIP from None -> VVV -> VVVVV -> None while preserving DefaultName, HideID=true, Locked=true.
	slipVVV := bbs.SLIPVVV
	updatedVVV, err := svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{SLIP: &slipVVV})
	if err != nil || updatedVVV.Rules.SLIP != bbs.SLIPVVV {
		t.Fatalf("UpdateBoard SLIP=vvv failed: %+v, err=%v", updatedVVV, err)
	}
	if reloadedVVV, err := svc.GetBoard(ctx, board.ID); err != nil || reloadedVVV.Rules.SLIP != bbs.SLIPVVV {
		t.Fatalf("expected persisted SLIP=vvv after reload, got %+v, err=%v", reloadedVVV, err)
	}

	slipOn := bbs.SLIPVVVVV
	updatedOn, err := svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{SLIP: &slipOn})
	if err != nil {
		t.Fatalf("UpdateBoard SLIP=vvvvv failed: %v", err)
	}
	if updatedOn.Rules.SLIP != bbs.SLIPVVVVV || !updatedOn.Locked || !updatedOn.Rules.HideID || updatedOn.Rules.DefaultName != "初期名無し" {
		t.Fatalf("unexpected board after SLIP=vvvvv: %+v", updatedOn)
	}
	reloadedOn, err := svc.GetBoard(ctx, board.ID)
	if err != nil || reloadedOn.Rules.SLIP != bbs.SLIPVVVVV || !reloadedOn.Locked || !reloadedOn.Rules.HideID || reloadedOn.Rules.DefaultName != "初期名無し" {
		t.Fatalf("expected persisted SLIP=vvvvv after reload, got %+v, err=%v", reloadedOn, err)
	}

	// Update SLIP back to None (zero value must persist) and keep untouched fields intact.
	slipOff := bbs.SLIPNone
	if _, err := svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{SLIP: &slipOff}); err != nil {
		t.Fatalf("UpdateBoard SLIP=none failed: %v", err)
	}
	reloadedOff, err := svc.GetBoard(ctx, board.ID)
	if err != nil || reloadedOff.Rules.SLIP != bbs.SLIPNone || !reloadedOff.Locked || !reloadedOff.Rules.HideID || reloadedOff.Rules.DefaultName != "初期名無し" {
		t.Fatalf("expected persisted SLIP=none after reload, got %+v, err=%v", reloadedOff, err)
	}

	// Unlock board and verify long event + nickname + MMMM-XXXX SLIP text persists cleanly in BBSPost.
	lockedFalse := false
	if _, err := svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{Locked: &lockedFalse, SLIP: &slipOn}); err != nil {
		t.Fatalf("unlock + SLIP=vvvvv failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, opUser); err != nil {
		t.Fatalf("AcceptPolicy opUser failed: %v", err)
	}
	if err := svc.SetSlipEvents([]bbs.SlipEventDefinition{
		{ID: "long_evt", Label: strings.Repeat("ｲﾍﾞﾝﾄ", 4), StartDate: "01-01", Mode: bbs.SlipEventModeAppend},
	}); err != nil {
		t.Fatalf("SetSlipEvents failed: %v", err)
	}
	_, thSlip, firstSlipPost, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildID,
		UserID:  opUser,
		Title:   "SLIP永続化テスト",
		RawName: "!id:on",
		RawBody: "本文",
		SlipContext: bbs.SlipContext{
			MemberNick:     "テストニック",
			IsGuildBooster: true,
		},
		Now: time.Date(2026, 1, 1, 12, 0, 0, 0, bbs.JSTLocation),
	})
	if err != nil {
		t.Fatalf("CreateThread with event SLIP failed: %v", err)
	}
	listPosts, err := svc.ListPosts(ctx, thSlip.ID, 0, 10)
	if err != nil || len(listPosts) != 1 || listPosts[0].SlipText == "" || listPosts[0].SlipText != firstSlipPost.SlipText {
		t.Fatalf("expected persisted SlipText %q, got %+v, err=%v", firstSlipPost.SlipText, listPosts, err)
	}
}

func TestAdminCapsAndSlipEvents_SeedPersistenceAndLiveReload(t *testing.T) {
	store, svc := openTestService(t)
	ctx := context.Background()

	opUser := snowflake.ID(9999)
	userA := snowflake.ID(7001)
	userB := snowflake.ID(7002)

	// 1. Empty DB seeds from YAML and reflects immediately in memory.
	initialCaps := []bbs.CapDefinition{
		{ID: "Admin", Name: "管理人", Description: "公式", GrantOperators: true, Users: []snowflake.ID{userA}},
	}
	initialSlips := []bbs.SlipEventDefinition{
		{ID: "sakura", Label: "ｻｸﾗ", StartDate: "04-01", EndDate: "04-05", Mode: bbs.SlipEventModeOverride},
	}
	if err := svc.LoadOrSeedAdminCaps(ctx, initialCaps); err != nil {
		t.Fatalf("LoadOrSeedAdminCaps initial failed: %v", err)
	}
	if err := svc.LoadOrSeedSlipEvents(ctx, initialSlips); err != nil {
		t.Fatalf("LoadOrSeedSlipEvents initial failed: %v", err)
	}
	if caps := svc.ListAvailableCaps(ctx, opUser, uuid.Nil); len(caps) != 1 || caps[0].ID != "Admin" {
		t.Fatalf("expected operator cap [Admin], got %+v", caps)
	}
	aprDay := time.Date(2026, 4, 2, 12, 0, 0, 0, bbs.JSTLocation)
	if slip := svc.Identity.GenerateSlip(bbs.SLIPVVV, uuid.New(), bbs.ScopeGlobal, 0, userA, bbs.SlipContext{}, aprDay); slip != "ｻｸﾗ" {
		t.Fatalf("expected seeded slip event ｻｸﾗ, got %q", slip)
	}

	// 2. Subsequent LoadOrSeed with different YAML ignores YAML because DB is already authoritative.
	if err := svc.LoadOrSeedAdminCaps(ctx, []bbs.CapDefinition{
		{ID: "other", Name: "別キャップ", Users: []snowflake.ID{userB}},
	}); err != nil {
		t.Fatalf("LoadOrSeedAdminCaps restart failed: %v", err)
	}
	if list, err := svc.ListAdminCaps(ctx); err != nil || len(list) != 1 || list[0].ID != "Admin" {
		t.Fatalf("expected DB cap [Admin] to win over YAML on restart, got %+v, err=%v", list, err)
	}

	// 3. Invalid YAML fails closed even when DB is seeded.
	if err := svc.LoadOrSeedAdminCaps(ctx, []bbs.CapDefinition{{ID: bbs.CapSelectNoneValue, Name: "bad"}}); !errors.Is(err, bbs.ErrInvalidCapConfig) {
		t.Fatalf("expected ErrInvalidCapConfig on invalid YAML, got %v", err)
	}
	if err := svc.LoadOrSeedSlipEvents(ctx, []bbs.SlipEventDefinition{{ID: "bad", Label: "x", StartDate: "99-99"}}); !errors.Is(err, bbs.ErrInvalidSlipConfig) {
		t.Fatalf("expected ErrInvalidSlipConfig on invalid YAML, got %v", err)
	}

	// 4. Create / Update (case-insensitive) / ErrAlreadyExists / ErrNotFound / Remove.
	if _, err := svc.CreateAdminCap(ctx, bbs.CapDefinition{ID: "admin", Name: "dup"}); !errors.Is(err, bbs.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on duplicate cap ID, got %v", err)
	}
	createdCap, err := svc.CreateAdminCap(ctx, bbs.CapDefinition{
		ID:             "notice",
		Name:           "お知らせ",
		Description:    "告知",
		GrantOperators: false,
		Users:          []snowflake.ID{userB},
	})
	if err != nil || createdCap.ID != "notice" {
		t.Fatalf("CreateAdminCap failed: cap=%+v err=%v", createdCap, err)
	}
	if caps := svc.ListAvailableCaps(ctx, userB, uuid.Nil); len(caps) != 1 || caps[0].ID != "notice" {
		t.Fatalf("expected live userB cap [notice], got %+v", caps)
	}
	updatedCap, err := svc.UpdateAdminCap(ctx, "NOTICE", bbs.CapDefinition{
		Name:  "お知らせ改",
		Users: []snowflake.ID{userA, userB},
	})
	if err != nil || updatedCap.ID != "notice" || updatedCap.Name != "お知らせ改" {
		t.Fatalf("UpdateAdminCap case-insensitive failed: cap=%+v err=%v", updatedCap, err)
	}
	if _, err := svc.CreateSlipEvent(ctx, bbs.SlipEventDefinition{
		ID:        "exact_day",
		Label:     "ｷﾈﾝﾋﾞ",
		StartDate: "2026-08-15",
		EndDate:   "2026-08-16",
		Mode:      bbs.SlipEventModeAppend,
	}); err != nil {
		t.Fatalf("CreateSlipEvent YYYY-MM-DD failed: %v", err)
	}
	augDay := time.Date(2026, 8, 15, 12, 0, 0, 0, bbs.JSTLocation)
	if got := svc.Identity.GenerateSlip(bbs.SLIPVVV, uuid.New(), bbs.ScopeGlobal, 0, userA, bbs.SlipContext{}, augDay); !strings.HasPrefix(got, "ｷﾈﾝﾋﾞ ") {
		t.Fatalf("expected YYYY-MM-DD append slip event ｷﾈﾝﾋﾞ ..., got %q", got)
	}
	if _, err := svc.UpdateSlipEvent(ctx, "EXACT_DAY", bbs.SlipEventDefinition{
		Label:     "ﾊﾁｶﾞﾂ",
		StartDate: "2026-08-15",
		EndDate:   "2026-08-16",
		Mode:      bbs.SlipEventModeOverride,
	}); err != nil {
		t.Fatalf("UpdateSlipEvent failed: %v", err)
	}
	if got := svc.Identity.GenerateSlip(bbs.SLIPVVV, uuid.New(), bbs.ScopeGlobal, 0, userA, bbs.SlipContext{}, augDay); got != "ﾊﾁｶﾞﾂ" {
		t.Fatalf("expected updated override slip event ﾊﾁｶﾞﾂ, got %q", got)
	}

	// 5. Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for range 10 {
				_ = svc.ListAvailableCaps(ctx, userA, uuid.Nil)
				_ = svc.Identity.GenerateSlip(bbs.SLIPVVV, uuid.New(), bbs.ScopeGlobal, 0, userA, bbs.SlipContext{}, augDay)
				if n%2 == 0 {
					_, _ = store.GetBBSStats(ctx)
				}
			}
		}(i)
	}
	for i := range 4 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, _ = svc.UpdateAdminCap(ctx, "notice", bbs.CapDefinition{
				Name:  fmt.Sprintf("お知らせ%d", n),
				Users: []snowflake.ID{userA, userB},
			})
		}(i)
	}
	wg.Wait()

	// 6. Deleting all caps/events marks seeded, so YAML will NOT resurrect them on restart.
	if err := svc.RemoveAdminCap(ctx, "ADMIN"); err != nil {
		t.Fatalf("RemoveAdminCap ADMIN failed: %v", err)
	}
	if err := svc.RemoveAdminCap(ctx, "notice"); err != nil {
		t.Fatalf("RemoveAdminCap notice failed: %v", err)
	}
	if err := svc.RemoveAdminCap(ctx, "missing"); !errors.Is(err, bbs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on missing cap delete, got %v", err)
	}
	if err := svc.RemoveSlipEvent(ctx, "sakura"); err != nil {
		t.Fatalf("RemoveSlipEvent sakura failed: %v", err)
	}
	if err := svc.RemoveSlipEvent(ctx, "EXACT_DAY"); err != nil {
		t.Fatalf("RemoveSlipEvent exact_day failed: %v", err)
	}
	if err := svc.RemoveSlipEvent(ctx, "missing"); !errors.Is(err, bbs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on missing slip delete, got %v", err)
	}

	if err := svc.LoadOrSeedAdminCaps(ctx, initialCaps); err != nil {
		t.Fatalf("LoadOrSeedAdminCaps after delete-all failed: %v", err)
	}
	if caps, err := svc.ListAdminCaps(ctx); err != nil || len(caps) != 0 {
		t.Fatalf("expected deleted caps to stay empty after restart, got %+v, err=%v", caps, err)
	}
	if err := svc.LoadOrSeedSlipEvents(ctx, initialSlips); err != nil {
		t.Fatalf("LoadOrSeedSlipEvents after delete-all failed: %v", err)
	}
	if evs, err := svc.ListSlipEvents(ctx); err != nil || len(evs) != 0 {
		t.Fatalf("expected deleted slip events to stay empty after restart, got %+v, err=%v", evs, err)
	}
}

func TestAdminQueries_UpdateCategory_ThreadSearch_Mounts_Stats(t *testing.T) {
	store, svc := openTestService(t)
	ctx := context.Background()
	guildID := snowflake.ID(555001)
	userID := snowflake.ID(666001)
	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: userID}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
		t.Fatalf("AcceptPolicy failed: %v", err)
	}
	user2 := snowflake.ID(666002)
	if _, err := svc.AcceptPolicy(ctx, user2); err != nil {
		t.Fatalf("AcceptPolicy user2 failed: %v", err)
	}

	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope: bbs.ScopeLocal, GuildID: &guildID, Slug: "old", Name: "OldCat", SortOrder: 1,
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	newName := "UpdatedCat"
	newSlug := "newcat"
	newDesc := "Updated Desc"
	newSort := 7
	updatedCat, err := svc.UpdateCategory(ctx, cat.ID, bbs.UpdateCategoryInput{
		Name: &newName, Slug: &newSlug, Description: &newDesc, SortOrder: &newSort,
	})
	if err != nil || updatedCat.Name != "UpdatedCat" || updatedCat.Slug != "newcat" || updatedCat.SortOrder != 7 {
		t.Fatalf("UpdateCategory failed: %+v, err=%v", updatedCat, err)
	}

	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID, Scope: bbs.ScopeLocal, GuildID: &guildID, Slug: "misc", Name: "MiscBoard",
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}

	if err := store.CreateBoardMount(ctx, &bbs.BoardMount{
		BoardID: board.ID, GuildID: guildID, ChannelID: snowflake.ID(777001), Locale: "ja", Active: true,
	}); err != nil {
		t.Fatalf("CreateBoardMount 1 failed: %v", err)
	}
	inactive := &bbs.BoardMount{
		BoardID: board.ID, GuildID: guildID, ChannelID: snowflake.ID(777002), Locale: "en-US", Active: false,
	}
	if err := store.CreateBoardMount(ctx, inactive); err != nil {
		t.Fatalf("CreateBoardMount 2 failed: %v", err)
	}
	if err := store.DeactivateBoardMount(ctx, inactive.ID); err != nil {
		t.Fatalf("DeactivateBoardMount failed: %v", err)
	}
	onlyActive := true
	activeMounts, err := svc.ListBoardMounts(ctx, bbs.BoardMountFilter{BoardID: &board.ID, Active: &onlyActive})
	if err != nil || len(activeMounts) != 1 || activeMounts[0].ChannelID != snowflake.ID(777001) {
		t.Fatalf("expected 1 active mount, got %+v, err=%v", activeMounts, err)
	}

	_, thWild, p1, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID, GuildID: guildID, UserID: userID, Title: "100%テスト_検索スレ", RawBody: "OP body",
		Now: time.Now().Add(-5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateThread 1 failed: %v", err)
	}
	_, thOther, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID, GuildID: guildID, UserID: user2, Title: "100XテストY他スレ", RawBody: "Other",
		Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("CreateThread 2 failed: %v", err)
	}
	if _, _, err := svc.ArchiveThreadByAdmin(ctx, thOther.ID); err != nil {
		t.Fatalf("ArchiveThreadByAdmin failed: %v", err)
	}

	// Literal % and _ in Query must NOT match thOther ("100XテストY...").
	matched, err := svc.ListThreads(ctx, bbs.ThreadFilter{Query: "%テスト_"})
	if err != nil || len(matched) != 1 || matched[0].ID != thWild.ID {
		t.Fatalf("expected literal LIKE match on thWild only, got %+v, err=%v", matched, err)
	}

	reporterID := snowflake.ID(888001)
	if _, err := svc.AcceptPolicy(ctx, reporterID); err != nil {
		t.Fatalf("AcceptPolicy reporter failed: %v", err)
	}
	rep, err := svc.CreateReport(ctx, guildID, reporterID, p1.ID, "spam link")
	if err != nil {
		t.Fatalf("SubmitReport failed: %v", err)
	}
	gotRep, gotAudit, err := svc.InspectReportForAdmin(ctx, rep.ID)
	if err != nil || gotRep.ID != rep.ID || gotAudit == nil || gotAudit.AuthorUserID != userID {
		t.Fatalf("InspectReportForAdmin failed: rep=%+v audit=%+v err=%v", gotRep, gotAudit, err)
	}

	ban, err := svc.CreateBanByAdmin(ctx, bbs.AdminBanInput{
		Scope: bbs.ScopeLocal, PostID: &p1.ID, Reason: "test ban", DurationHours: 2, ActorID: snowflake.ID(9999),
	})
	if err != nil || ban.GuildID == nil || *ban.GuildID != guildID || ban.TargetUserID == nil || *ban.TargetUserID != userID {
		t.Fatalf("CreateBanByAdmin with PostID fallback failed: %+v, err=%v", ban, err)
	}
	past := time.Now().Add(-1 * time.Hour)
	if err := store.CreateBan(ctx, &bbs.Ban{
		Scope: bbs.ScopeGlobal, PosterHash: "expiredhash", CreatedBy: snowflake.ID(9999), ExpiresAt: &past,
	}); err != nil {
		t.Fatalf("CreateBan expired failed: %v", err)
	}

	st, err := svc.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if st.Categories != 1 || st.Boards != 1 || st.ActiveThreads != 1 || st.OpenReports != 1 || st.ActiveBans != 1 {
		t.Fatalf("unexpected BBSStats: %+v", st)
	}

	if _, err := svc.ResolveReportForAdmin(ctx, rep.ID, bbs.ReportStatusResolved, snowflake.ID(9999), "handled"); err != nil {
		t.Fatalf("ResolveReportForAdmin failed: %v", err)
	}
	aboned, thAfter, err := svc.AbonePostByAdmin(ctx, p1.ID, "removed")
	if err != nil || !aboned.Abone || thAfter.ID != thWild.ID {
		t.Fatalf("AbonePostByAdmin failed: post=%+v err=%v", aboned, err)
	}
	if err := svc.DeleteBan(ctx, ban.ID); err != nil {
		t.Fatalf("DeleteBan failed: %v", err)
	}
}

func TestSeedAdminCapsAndSlipEvents_ConcurrentFirstBoot(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "seed_race.db")
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL", filepath.ToSlash(dbPath))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("AutoMigrate failed: %v", err)
	}
	sqlDB.SetMaxOpenConns(8)

	store := gormstore.New(db)
	initialCaps := []bbs.CapDefinition{
		{ID: "admin", Name: "管理人", Description: "公式", GrantOperators: true, Users: []snowflake.ID{1001}},
		{ID: "staff", Name: "スタッフ", Description: "案内", Users: []snowflake.ID{1002}},
	}
	initialSlips := []bbs.SlipEventDefinition{
		{ID: "sakura", Label: "ｻｸﾗ", StartDate: "04-01", EndDate: "04-05", Mode: bbs.SlipEventModeOverride},
		{ID: "natsu", Label: "ﾅﾂ", StartDate: "08-01", EndDate: "08-03", Mode: bbs.SlipEventModeAppend},
	}

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	capErrs := make([]error, workers)
	capCounts := make([]int, workers)
	slipErrs := make([]error, workers)
	slipCounts := make([]int, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			caps, cErr := store.SeedAdminCapsIfEmpty(ctx, initialCaps)
			capErrs[idx] = cErr
			capCounts[idx] = len(caps)
			slips, sErr := store.SeedSlipEventsIfEmpty(ctx, initialSlips)
			slipErrs[idx] = sErr
			slipCounts[idx] = len(slips)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		if capErrs[i] != nil {
			t.Fatalf("worker %d SeedAdminCapsIfEmpty failed: %v", i, capErrs[i])
		}
		if capCounts[i] != len(initialCaps) {
			t.Fatalf("worker %d expected %d caps, got %d", i, len(initialCaps), capCounts[i])
		}
		if slipErrs[i] != nil {
			t.Fatalf("worker %d SeedSlipEventsIfEmpty failed: %v", i, slipErrs[i])
		}
		if slipCounts[i] != len(initialSlips) {
			t.Fatalf("worker %d expected %d slips, got %d", i, len(initialSlips), slipCounts[i])
		}
	}

	// Deleting all caps/events must keep seed marker active so re-seeding does not resurrect defaults.
	for _, c := range initialCaps {
		if err := store.DeleteAdminCap(ctx, c.ID); err != nil {
			t.Fatalf("DeleteAdminCap %s failed: %v", c.ID, err)
		}
	}
	for _, s := range initialSlips {
		if err := store.DeleteSlipEvent(ctx, s.ID); err != nil {
			t.Fatalf("DeleteSlipEvent %s failed: %v", s.ID, err)
		}
	}
	if got, err := store.SeedAdminCapsIfEmpty(ctx, initialCaps); err != nil || len(got) != 0 {
		t.Fatalf("expected no cap resurrection after delete, got %+v err=%v", got, err)
	}
	if got, err := store.SeedSlipEventsIfEmpty(ctx, initialSlips); err != nil || len(got) != 0 {
		t.Fatalf("expected no slip resurrection after delete, got %+v err=%v", got, err)
	}
}

func TestCreateBanByAdmin_GuildPostConsistencyAndCrossScope(t *testing.T) {
	ctx := context.Background()
	store, svc := openTestService(t)

	guildA := snowflake.ID(11001)
	guildB := snowflake.ID(11002)
	userLocal := snowflake.ID(21001)
	userGlobal1 := snowflake.ID(21002)
	userGlobal2 := snowflake.ID(21003)
	actor := snowflake.ID(9999)

	for _, gid := range []snowflake.ID{guildA, guildB} {
		if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: gid, Enabled: true, ActorUserID: actor}); err != nil {
			t.Fatalf("SetupGuild %d failed: %v", gid, err)
		}
	}
	for _, uid := range []snowflake.ID{userLocal, userGlobal1, userGlobal2} {
		if _, err := svc.AcceptPolicy(ctx, uid); err != nil {
			t.Fatalf("AcceptPolicy %d failed: %v", uid, err)
		}
	}

	catA, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope: bbs.ScopeLocal, GuildID: &guildA, Slug: "cat-a", Name: "ローカルA",
	})
	if err != nil {
		t.Fatalf("CreateCategory local failed: %v", err)
	}
	boardLocalA, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: catA.ID, Scope: bbs.ScopeLocal, GuildID: &guildA, Slug: "board-a", Name: "ローカル板A",
	})
	if err != nil {
		t.Fatalf("CreateBoard local failed: %v", err)
	}
	catG, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope: bbs.ScopeGlobal, Slug: "cat-g", Name: "グローバル",
	})
	if err != nil {
		t.Fatalf("CreateCategory global failed: %v", err)
	}
	boardGlobal, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: catG.ID, Scope: bbs.ScopeGlobal, Slug: "board-g", Name: "グローバル板",
	})
	if err != nil {
		t.Fatalf("CreateBoard global failed: %v", err)
	}

	_, _, localPostA, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: boardLocalA.ID, GuildID: guildA, UserID: userLocal, Title: "Local Thread", RawBody: "Local OP",
	})
	if err != nil {
		t.Fatalf("CreateThread local failed: %v", err)
	}
	_, globalTh1, globalPostWithMirrorA, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: boardGlobal.ID, GuildID: guildA, UserID: userGlobal1, Title: "Global Thread Mirrored", RawBody: "Global OP 1",
		Now: time.Now().Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CreateThread global 1 failed: %v", err)
	}
	mountGlobalA := &bbs.BoardMount{
		ID: uuid.New(), BoardID: boardGlobal.ID, GuildID: guildA, ChannelID: snowflake.ID(70001), Locale: "ja", Active: true,
	}
	if err := store.CreateBoardMount(ctx, mountGlobalA); err != nil {
		t.Fatalf("CreateBoardMount global failed: %v", err)
	}
	if err := store.CreateThreadAndPostMirror(ctx,
		&bbs.ThreadMirror{ThreadID: globalTh1.ID, BoardMountID: mountGlobalA.ID, GuildID: guildA, DiscordThreadID: snowflake.ID(80001)},
		&bbs.PostMirror{PostID: globalPostWithMirrorA.ID, ThreadID: globalTh1.ID, ResNumber: 1, GuildID: guildA, DiscordMessageID: snowflake.ID(90001)},
	); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}
	_, _, globalPostNoMirror, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: boardGlobal.ID, GuildID: guildA, UserID: userGlobal2, Title: "Global Thread Unmirrored", RawBody: "Global OP 2",
		Now: time.Now().Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("CreateThread global 2 failed: %v", err)
	}

	// 1. ScopeLocal + mismatched GuildID + local PostID must be rejected.
	if _, err := svc.CreateBanByAdmin(ctx, bbs.AdminBanInput{
		Scope: bbs.ScopeLocal, GuildID: guildB, PostID: &localPostA.ID, Reason: "mismatch", ActorID: actor,
	}); !errors.Is(err, bbs.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for mismatched guildB vs localPostA, got %v", err)
	}

	// 2. ScopeLocal + mismatched GuildID + mirrored global PostID must be rejected.
	if _, err := svc.CreateBanByAdmin(ctx, bbs.AdminBanInput{
		Scope: bbs.ScopeLocal, GuildID: guildB, PostID: &globalPostWithMirrorA.ID, Reason: "mismatch global", ActorID: actor,
	}); !errors.Is(err, bbs.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for mismatched guildB vs globalPostWithMirrorA, got %v", err)
	}

	// 3. ScopeLocal + GuildID(A) + unmirrored global PostID (postGuildID==0) must be rejected.
	if _, err := svc.CreateBanByAdmin(ctx, bbs.AdminBanInput{
		Scope: bbs.ScopeLocal, GuildID: guildA, PostID: &globalPostNoMirror.ID, Reason: "unknown guild", ActorID: actor,
	}); !errors.Is(err, bbs.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for local ban on global post with no guild record, got %v", err)
	}

	// 4. Cross-scope: ScopeGlobal + localPostA must derive global PosterHash (not copy local post's PosterHash).
	globalBan, err := svc.CreateBanByAdmin(ctx, bbs.AdminBanInput{
		Scope: bbs.ScopeGlobal, PostID: &localPostA.ID, Reason: "cross scope global", ActorID: actor,
	})
	if err != nil {
		t.Fatalf("CreateBanByAdmin ScopeGlobal on local post failed: %v", err)
	}
	wantGlobalHash := svc.Identity.GeneratePosterHash(bbs.ScopeGlobal, 0, userLocal)
	if globalBan.PosterHash != wantGlobalHash || globalBan.PosterHash == localPostA.PosterHash {
		t.Fatalf("expected global PosterHash %q (!= local %q), got %q", wantGlobalHash, localPostA.PosterHash, globalBan.PosterHash)
	}
	if err := svc.DeleteBan(ctx, globalBan.ID); err != nil {
		t.Fatalf("DeleteBan global failed: %v", err)
	}

	// 5. Cross-scope: ScopeLocal + GuildID(A) + globalPostWithMirrorA must derive local PosterHash for GuildA (not copy global post's PosterHash).
	localBanFromGlobal, err := svc.CreateBanByAdmin(ctx, bbs.AdminBanInput{
		Scope: bbs.ScopeLocal, GuildID: guildA, PostID: &globalPostWithMirrorA.ID, Reason: "cross scope local", ActorID: actor,
	})
	if err != nil {
		t.Fatalf("CreateBanByAdmin ScopeLocal on mirrored global post failed: %v", err)
	}
	wantLocalHash := svc.Identity.GeneratePosterHash(bbs.ScopeLocal, guildA, userGlobal1)
	if localBanFromGlobal.PosterHash != wantLocalHash || localBanFromGlobal.PosterHash == globalPostWithMirrorA.PosterHash {
		t.Fatalf("expected local PosterHash %q (!= global %q), got %q", wantLocalHash, globalPostWithMirrorA.PosterHash, localBanFromGlobal.PosterHash)
	}
	banned, err := store.IsBanned(ctx, bbs.ScopeLocal, guildA, wantLocalHash, userGlobal1, time.Now())
	if err != nil || !banned {
		t.Fatalf("expected IsBanned=true with recomputed local hash, got banned=%v err=%v", banned, err)
	}

	// 6. ScopeLocal + GuildID(0) + localPostA fills GuildID automatically.
	autoBan, err := svc.CreateBanByAdmin(ctx, bbs.AdminBanInput{
		Scope: bbs.ScopeLocal, PostID: &localPostA.ID, Reason: "auto guild", ActorID: actor,
	})
	if err != nil || autoBan.GuildID == nil || *autoBan.GuildID != guildA {
		t.Fatalf("expected auto-filled guildA ban, got %+v err=%v", autoBan, err)
	}
}

func TestUpdateBoard_MaxResAndDatOchiRules(t *testing.T) {
	ctx := context.Background()
	_, svc := openTestService(t)

	guildID := snowflake.ID(12001)
	userID := snowflake.ID(22001)
	userID2 := snowflake.ID(22002)
	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: userID}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
		t.Fatalf("AcceptPolicy failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userID2); err != nil {
		t.Fatalf("AcceptPolicy userID2 failed: %v", err)
	}
	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{
		Scope: bbs.ScopeLocal, GuildID: &guildID, Slug: "rules", Name: "ルール",
	})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID, Scope: bbs.ScopeLocal, GuildID: &guildID, Slug: "test", Name: "テスト板",
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}

	// Create thread1 before updating board rules; snapshot must stay untouched after update.
	_, th1, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID, GuildID: guildID, UserID: userID, Title: "Before Update", RawBody: "Body 1",
		Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("CreateThread 1 failed: %v", err)
	}

	maxRes := uint32(500)
	idleOff := bbs.DatOchiDisabled
	lowRes := 72
	upd, err := svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{
		MaxRes:             &maxRes,
		DatOchiIdleHours:   &idleOff,
		DatOchiLowResHours: &lowRes,
	})
	if err != nil || upd.Rules.MaxRes != 500 || upd.Rules.DatOchiIdleHours != -1 || upd.Rules.DatOchiLowResHours != 72 {
		t.Fatalf("UpdateBoard rules failed: %+v err=%v", upd, err)
	}

	// Partial update of Name preserves rule fields.
	newName := "テスト板改"
	renamed, err := svc.UpdateBoard(ctx, board.ID, bbs.UpdateBoardInput{Name: &newName})
	if err != nil || renamed.Name != newName || renamed.Rules.MaxRes != 500 || renamed.Rules.DatOchiIdleHours != -1 || renamed.Rules.DatOchiLowResHours != 72 {
		t.Fatalf("partial UpdateBoard lost rule fields: %+v err=%v", renamed, err)
	}

	// Existing thread1 retains original snapshot; new thread2 inherits updated rules.
	reloadedTh1, err := svc.GetThread(ctx, th1.ID)
	if err != nil || reloadedTh1.Rules.MaxRes != bbs.DefaultMaxRes || reloadedTh1.Rules.DatOchiIdleHours != bbs.DefaultDatOchiIdleHrs || reloadedTh1.Rules.DatOchiLowResHours != bbs.DefaultDatOchiLowResHr {
		t.Fatalf("existing thread snapshot changed unexpectedly: %+v err=%v", reloadedTh1, err)
	}
	_, th2, _, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID, GuildID: guildID, UserID: userID2, Title: "After Update", RawBody: "Body 2",
		Now: time.Now().Add(time.Minute),
	})
	if err != nil || th2.Rules.MaxRes != 500 || th2.Rules.DatOchiIdleHours != -1 || th2.Rules.DatOchiLowResHours != 72 {
		t.Fatalf("new thread did not inherit updated rules: %+v err=%v", th2, err)
	}

	// Validation boundary checks.
	zeroRes := uint32(0)
	tooLargeRes := bbs.MaxBoardMaxRes + 1
	zeroHrs := 0
	tooLowHrs := -2
	tooHighHrs := bbs.MaxArchiveDays*24 + 1
	invalidCases := []bbs.UpdateBoardInput{
		{MaxRes: &zeroRes},
		{MaxRes: &tooLargeRes},
		{DatOchiIdleHours: &zeroHrs},
		{DatOchiIdleHours: &tooLowHrs},
		{DatOchiIdleHours: &tooHighHrs},
		{DatOchiLowResHours: &zeroHrs},
		{DatOchiLowResHours: &tooLowHrs},
		{DatOchiLowResHours: &tooHighHrs},
	}
	for i, tc := range invalidCases {
		if _, err := svc.UpdateBoard(ctx, board.ID, tc); !errors.Is(err, bbs.ErrInvalidBoardRules) {
			t.Fatalf("case %d expected ErrInvalidBoardRules, got %v", i, err)
		}
	}
}

type legacyBBSThread struct {
	ID                 uuid.UUID          `gorm:"type:varchar(36);primaryKey"`
	BoardID            uuid.UUID          `gorm:"type:varchar(36);not null;index"`
	Board              gormstore.BBSBoard `gorm:"foreignKey:BoardID;constraint:OnDelete:CASCADE;"`
	ProviderKey        string             `gorm:"type:varchar(64);not null"`
	ExternalID         string             `gorm:"type:varchar(191)"`
	Title              string             `gorm:"type:varchar(128);not null"`
	Status             string             `gorm:"type:varchar(16);not null;index"`
	ResCount           uint32             `gorm:"not null;default:0"`
	DefaultName        string             `gorm:"type:varchar(64);not null"`
	HideID             bool               `gorm:"not null;default:false"`
	SLIPLevel          int                `gorm:"column:slip_level;not null;default:0"`
	MaxRes             uint32             `gorm:"not null;default:1000"`
	DatOchiIdleHours   int                `gorm:"not null;default:1200"`
	DatOchiLowResHours int                `gorm:"not null;default:240"`
	ExtDat             string             `gorm:"type:varchar(191)"`
	OwnerPosterHash    string             `gorm:"type:varchar(32);not null"`
	OwnerAnonID        string             `gorm:"type:varchar(32);not null"`
	BumpedAt           time.Time          `gorm:"not null;index"`
	ArchivedAt         *time.Time         `gorm:""`
	CreatedAt          time.Time          `gorm:"not null"`
	UpdatedAt          time.Time          `gorm:"not null"`
}

func (legacyBBSThread) TableName() string { return "bbs_threads" }

type legacyBBSPost struct {
	ID           uuid.UUID       `gorm:"type:varchar(36);primaryKey"`
	ThreadID     uuid.UUID       `gorm:"type:varchar(36);not null;uniqueIndex:idx_bbs_thread_res"`
	Thread       legacyBBSThread `gorm:"foreignKey:ThreadID;constraint:OnDelete:CASCADE;"`
	ResNumber    uint32          `gorm:"not null;uniqueIndex:idx_bbs_thread_res"`
	Name         string          `gorm:"type:varchar(64);not null"`
	Trip         string          `gorm:"type:varchar(32)"`
	Cap          string          `gorm:"type:varchar(64)"`
	SlipText     string          `gorm:"type:varchar(96)"`
	AnonID       string          `gorm:"type:varchar(32)"`
	PosterHash   string          `gorm:"type:varchar(32);not null;index"`
	IsOP         bool            `gorm:"not null;default:false"`
	Body         string          `gorm:"type:text;not null"`
	Abone        bool            `gorm:"not null;default:false"`
	AboneReason  string          `gorm:"type:varchar(255)"`
	AuthorUserID snowflake.ID    `gorm:"not null;index"`
	CreatedAt    time.Time       `gorm:"not null"`
}

func (legacyBBSPost) TableName() string { return "bbs_posts" }

func TestDropLegacyOPColumns_MigratesExistingTables(t *testing.T) {
	ctx := context.Background()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	baseModels := gormstore.Models()
	legacyModels := make([]any, 0, len(baseModels))
	for _, m := range baseModels {
		switch m.(type) {
		case *gormstore.BBSThread:
			legacyModels = append(legacyModels, &legacyBBSThread{})
		case *gormstore.BBSPost:
			legacyModels = append(legacyModels, &legacyBBSPost{})
		default:
			legacyModels = append(legacyModels, m)
		}
	}
	if err := db.AutoMigrate(legacyModels...); err != nil {
		t.Fatalf("legacy AutoMigrate failed: %v", err)
	}

	now := time.Now()
	guildID := snowflake.ID(15001)
	userID := snowflake.ID(25001)
	catID := uuid.New()
	boardID := uuid.New()
	legacyThID := uuid.New()
	legacyPostID := uuid.New()

	if err := db.Create(&gormstore.BBSCategory{
		ID: catID, Scope: string(bbs.ScopeLocal), GuildID: &guildID, ProviderKey: bbs.DefaultProviderKey,
		Slug: "legacy-cat", Name: "レガシーカテゴリ", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert legacy category failed: %v", err)
	}
	if err := db.Create(&gormstore.BBSBoard{
		ID: boardID, CategoryID: catID, Scope: string(bbs.ScopeLocal), GuildID: &guildID, ProviderKey: bbs.DefaultProviderKey,
		Slug: "legacy-board", Name: "レガシー板", DefaultName: "名無し", MaxRes: 1000, DatOchiIdleHours: 1200, DatOchiLowResHours: 240,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert legacy board failed: %v", err)
	}
	if err := db.Create(&legacyBBSThread{
		ID: legacyThID, BoardID: boardID, ProviderKey: bbs.DefaultProviderKey, Title: "既存スレ", Status: string(bbs.ThreadStatusActive),
		ResCount: 1, DefaultName: "名無し", MaxRes: 1000, DatOchiIdleHours: 1200, DatOchiLowResHours: 240,
		OwnerPosterHash: "legacyhash0001", OwnerAnonID: "LEGACY01", BumpedAt: now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert legacy thread failed: %v", err)
	}
	if err := db.Create(&legacyBBSPost{
		ID: legacyPostID, ThreadID: legacyThID, ResNumber: 1, Name: "名無し", AnonID: "LEGACY01",
		PosterHash: "legacyhash0001", IsOP: true, Body: "既存レス", AuthorUserID: userID, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert legacy post failed: %v", err)
	}

	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("current AutoMigrate failed: %v", err)
	}
	if err := gormstore.DropLegacyOPColumns(db); err != nil {
		t.Fatalf("first DropLegacyOPColumns failed: %v", err)
	}
	if err := gormstore.DropLegacyOPColumns(db); err != nil {
		t.Fatalf("second (idempotent) DropLegacyOPColumns failed: %v", err)
	}

	m := db.Migrator()
	if m.HasColumn(&gormstore.BBSThread{}, "owner_poster_hash") {
		t.Fatal("expected bbs_threads.owner_poster_hash to be dropped")
	}
	if m.HasColumn(&gormstore.BBSThread{}, "owner_anon_id") {
		t.Fatal("expected bbs_threads.owner_anon_id to be dropped")
	}
	if m.HasColumn(&gormstore.BBSPost{}, "is_op") {
		t.Fatal("expected bbs_posts.is_op to be dropped")
	}

	store := gormstore.New(db)
	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(store)
	svc := bbs.NewService(
		reg,
		store,
		bbs.NewIdentityGenerator([]byte("legacy-drop-test-secret")),
		bbs.NewPolicyManager(bbs.PolicyConfig{Version: "2026-11-25"}),
		[]snowflake.ID{snowflake.ID(9999)},
	)

	// Existing rows remain readable.
	gotTh, err := store.GetThread(ctx, legacyThID)
	if err != nil || gotTh.Title != "既存スレ" {
		t.Fatalf("expected existing thread preserved, got %+v err=%v", gotTh, err)
	}
	gotPosts, err := store.ListPosts(ctx, legacyThID, 0, 10)
	if err != nil || len(gotPosts) != 1 || gotPosts[0].Body != "既存レス" {
		t.Fatalf("expected existing post preserved, got %+v err=%v", gotPosts, err)
	}

	// Creating a new thread and post succeeds after dropping NOT NULL legacy columns.
	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: userID}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
		t.Fatalf("AcceptPolicy failed: %v", err)
	}
	_, newTh, newOP, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: boardID, GuildID: guildID, UserID: userID, Title: "新規スレ", RawBody: "新規1レス",
	})
	if err != nil || newTh == nil || newOP == nil {
		t.Fatalf("CreateThread after DropLegacyOPColumns failed: %v", err)
	}
	replyUser := snowflake.ID(25002)
	if _, err := svc.AcceptPolicy(ctx, replyUser); err != nil {
		t.Fatalf("AcceptPolicy replyUser failed: %v", err)
	}
	_, _, replyPost, _, err := svc.CreatePost(ctx, bbs.CreatePostInput{
		ThreadID: newTh.ID, GuildID: guildID, UserID: replyUser, RawBody: ">>1 テスト",
	})
	if err != nil || replyPost == nil || replyPost.ResNumber != 2 {
		t.Fatalf("CreatePost after DropLegacyOPColumns failed: post=%+v err=%v", replyPost, err)
	}
}

func TestAdvanceThreadMirrorSyncContiguous(t *testing.T) {
	ctx := context.Background()
	store, svc := openTestService(t)

	guildID := snowflake.ID(31001)
	userID := snowflake.ID(32001)
	if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: userID}); err != nil {
		t.Fatalf("SetupGuild failed: %v", err)
	}
	if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
		t.Fatalf("AcceptPolicy failed: %v", err)
	}
	cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{Scope: bbs.ScopeGlobal, Name: "ContigCat"})
	if err != nil {
		t.Fatalf("CreateCategory failed: %v", err)
	}
	board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
		CategoryID: cat.ID,
		Scope:      bbs.ScopeGlobal,
		Name:       "ContigBoard",
		Rules:      bbs.BoardRules{MaxRes: 1000}.Normalize(),
	})
	if err != nil {
		t.Fatalf("CreateBoard failed: %v", err)
	}
	mount := &bbs.BoardMount{
		ID:        uuid.New(),
		BoardID:   board.ID,
		GuildID:   guildID,
		ChannelID: snowflake.ID(33001),
		Locale:    "ja",
		IsForum:   true,
		Active:    true,
	}
	if err := store.CreateBoardMount(ctx, mount); err != nil {
		t.Fatalf("CreateBoardMount failed: %v", err)
	}
	_, th, op, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
		BoardID: board.ID,
		GuildID: guildID,
		UserID:  userID,
		Title:   "Contiguous Watermark Thread",
		RawBody: "OP",
	})
	if err != nil {
		t.Fatalf("CreateThread failed: %v", err)
	}

	tm := &bbs.ThreadMirror{
		ID:              uuid.New(),
		ThreadID:        th.ID,
		BoardMountID:    mount.ID,
		GuildID:         guildID,
		DiscordThreadID: snowflake.ID(34001),
		SyncedUpToRes:   1,
	}
	opPM := &bbs.PostMirror{
		ID:               uuid.New(),
		PostID:           op.ID,
		ThreadID:         th.ID,
		ResNumber:        1,
		ThreadMirrorID:   tm.ID,
		GuildID:          guildID,
		DiscordMessageID: snowflake.ID(35001),
	}
	if err := store.CreateThreadAndPostMirror(ctx, tm, opPM); err != nil {
		t.Fatalf("CreateThreadAndPostMirror failed: %v", err)
	}

	addMirror := func(res uint32, msgID snowflake.ID) {
		t.Helper()
		if err := store.CreatePostMirror(ctx, &bbs.PostMirror{
			ID:               uuid.New(),
			PostID:           uuid.New(),
			ThreadID:         th.ID,
			ResNumber:        res,
			ThreadMirrorID:   tm.ID,
			GuildID:          guildID,
			DiscordMessageID: msgID,
		}); err != nil {
			t.Fatalf("CreatePostMirror(%d) failed: %v", res, err)
		}
	}

	// 1. Advancing without a recorded BBSPostMirror row for res 2 must not move watermark.
	wm, err := store.AdvanceThreadMirrorSyncContiguous(ctx, tm.ID, 2)
	if err != nil {
		t.Fatalf("AdvanceThreadMirrorSyncContiguous(2 without row) failed: %v", err)
	}
	if wm != 1 {
		t.Fatalf("expected watermark 1 without post mirror row, got %d", wm)
	}

	// 2. Out-of-order res 3 and 4 recorded while res 2 is missing -> watermark stays at 1.
	addMirror(3, snowflake.ID(35003))
	addMirror(4, snowflake.ID(35004))
	addMirror(6, snowflake.ID(35006))

	wm, err = store.AdvanceThreadMirrorSyncContiguous(ctx, tm.ID, 3)
	if err != nil {
		t.Fatalf("AdvanceThreadMirrorSyncContiguous(3) failed: %v", err)
	}
	if wm != 1 {
		t.Fatalf("expected watermark 1 with gap at res 2, got %d", wm)
	}
	reloaded, err := store.GetThreadMirror(ctx, tm.ID)
	if err != nil || reloaded.SyncedUpToRes != 1 {
		t.Fatalf("expected persisted watermark 1, got %+v err=%v", reloaded, err)
	}

	// 3. Filling res 2 advances contiguously across 2, 3, and 4, stopping before the gap at 5.
	addMirror(2, snowflake.ID(35002))
	wm, err = store.AdvanceThreadMirrorSyncContiguous(ctx, tm.ID, 2)
	if err != nil {
		t.Fatalf("AdvanceThreadMirrorSyncContiguous(2) failed: %v", err)
	}
	if wm != 4 {
		t.Fatalf("expected contiguous watermark 4 (stopping before missing 5), got %d", wm)
	}
	reloaded, err = store.GetThreadMirror(ctx, tm.ID)
	if err != nil || reloaded.SyncedUpToRes != 4 {
		t.Fatalf("expected persisted watermark 4, got %+v err=%v", reloaded, err)
	}

	// 4. Calling with an already-covered resNumber is a no-op.
	wm, err = store.AdvanceThreadMirrorSyncContiguous(ctx, tm.ID, 3)
	if err != nil {
		t.Fatalf("AdvanceThreadMirrorSyncContiguous(3) failed: %v", err)
	}
	if wm != 4 {
		t.Fatalf("expected watermark to remain 4, got %d", wm)
	}

	// 5. Filling res 5 advances contiguously across 5 and 6.
	addMirror(5, snowflake.ID(35005))
	wm, err = store.AdvanceThreadMirrorSyncContiguous(ctx, tm.ID, 5)
	if err != nil {
		t.Fatalf("AdvanceThreadMirrorSyncContiguous(5) failed: %v", err)
	}
	if wm != 6 {
		t.Fatalf("expected contiguous watermark 6, got %d", wm)
	}

	// 6. Backward compatibility after lazy-mirror catchup banner jump (AdvanceThreadMirrorSync -> 10).
	if err := store.AdvanceThreadMirrorSync(ctx, tm.ID, 10); err != nil {
		t.Fatalf("AdvanceThreadMirrorSync(10) failed: %v", err)
	}
	addMirror(11, snowflake.ID(35011))
	wm, err = store.AdvanceThreadMirrorSyncContiguous(ctx, tm.ID, 11)
	if err != nil {
		t.Fatalf("AdvanceThreadMirrorSyncContiguous(11) failed: %v", err)
	}
	if wm != 11 {
		t.Fatalf("expected contiguous watermark 11 after lazy catchup, got %d", wm)
	}
}

func TestAdvanceThreadMirrorSyncContiguousQueryPlan(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})
	if err := db.AutoMigrate(gormstore.Models()...); err != nil {
		t.Fatalf("AutoMigrate failed: %v", err)
	}

	type explainRow struct {
		ID      int    `gorm:"column:id"`
		Parent  int    `gorm:"column:parent"`
		NotUsed int    `gorm:"column:notused"`
		Detail  string `gorm:"column:detail"`
	}

	explain := func(query string, args ...any) string {
		t.Helper()
		var rows []explainRow
		if err := db.Raw("EXPLAIN QUERY PLAN "+query, args...).Scan(&rows).Error; err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN failed for %q: %v", query, err)
		}
		details := make([]string, len(rows))
		for i, r := range rows {
			details[i] = r.Detail
		}
		return strings.Join(details, " | ")
	}

	threadMirrorID := uuid.New()
	watermarkPlan := explain(
		"SELECT res_number FROM bbs_post_mirrors WHERE thread_mirror_id = ? AND res_number >= ? ORDER BY res_number ASC",
		threadMirrorID.String(),
		2,
	)
	upperPlan := strings.ToUpper(watermarkPlan)
	if strings.Contains(upperPlan, "SCAN ") {
		t.Fatalf("watermark query fell back to table scan: %s", watermarkPlan)
	}
	if strings.Contains(upperPlan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("watermark query requires temporary B-tree sort: %s", watermarkPlan)
	}
	if !strings.Contains(upperPlan, "SEARCH BBS_POST_MIRRORS USING COVERING INDEX") {
		t.Fatalf("expected covering index search on bbs_post_mirrors, got: %s", watermarkPlan)
	}
	if !strings.Contains(watermarkPlan, "idx_bbs_post_mirror_thread_mirror_res") {
		t.Fatalf("expected composite index idx_bbs_post_mirror_thread_mirror_res in plan, got: %s", watermarkPlan)
	}

	cleanupPlan := explain(
		"DELETE FROM bbs_post_mirrors WHERE thread_mirror_id IN (?, ?)",
		threadMirrorID.String(),
		uuid.New().String(),
	)
	upperCleanupPlan := strings.ToUpper(cleanupPlan)
	if strings.Contains(upperCleanupPlan, "SCAN ") {
		t.Fatalf("cascade mirror cleanup query fell back to table scan: %s", cleanupPlan)
	}
	if !strings.Contains(cleanupPlan, "idx_bbs_post_mirror_thread_mirror_res") {
		t.Fatalf("expected cascade mirror cleanup to use composite index leftmost prefix, got: %s", cleanupPlan)
	}
}

func BenchmarkAdvanceThreadMirrorSyncContiguous_1000Posts(b *testing.B) {
	ctx := context.Background()

	var (
		cumTotal  time.Duration
		n100Total time.Duration
		n500Total time.Duration
		n1000Sum  time.Duration
	)

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			b.Fatalf("failed to open sqlite: %v", err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			b.Fatalf("failed to get sql.DB: %v", err)
		}
		sqlDB.SetMaxOpenConns(1)
		if err := db.AutoMigrate(gormstore.Models()...); err != nil {
			_ = sqlDB.Close()
			b.Fatalf("AutoMigrate failed: %v", err)
		}

		store := gormstore.New(db)
		reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
		reg.Register(store)
		svc := bbs.NewService(
			reg,
			store,
			bbs.NewIdentityGenerator([]byte("sqlite-bench-secret")),
			bbs.NewPolicyManager(bbs.PolicyConfig{Version: "2026-11-25"}),
			[]snowflake.ID{snowflake.ID(9999)},
		)

		guildID := snowflake.ID(41001)
		userID := snowflake.ID(42001)
		if _, err := svc.SetupGuild(ctx, bbs.GuildSetupInput{GuildID: guildID, Enabled: true, ActorUserID: userID}); err != nil {
			_ = sqlDB.Close()
			b.Fatalf("SetupGuild failed: %v", err)
		}
		if _, err := svc.AcceptPolicy(ctx, userID); err != nil {
			_ = sqlDB.Close()
			b.Fatalf("AcceptPolicy failed: %v", err)
		}
		cat, err := svc.CreateCategory(ctx, bbs.CreateCategoryInput{Scope: bbs.ScopeGlobal, Name: "BenchCat"})
		if err != nil {
			_ = sqlDB.Close()
			b.Fatalf("CreateCategory failed: %v", err)
		}
		board, err := svc.CreateBoard(ctx, bbs.CreateBoardInput{
			CategoryID: cat.ID,
			Scope:      bbs.ScopeGlobal,
			Name:       "BenchBoard",
			Rules:      bbs.BoardRules{MaxRes: 1000}.Normalize(),
		})
		if err != nil {
			_ = sqlDB.Close()
			b.Fatalf("CreateBoard failed: %v", err)
		}
		mount := &bbs.BoardMount{
			ID:        uuid.New(),
			BoardID:   board.ID,
			GuildID:   guildID,
			ChannelID: snowflake.ID(43001),
			Locale:    "ja",
			IsForum:   true,
			Active:    true,
		}
		if err := store.CreateBoardMount(ctx, mount); err != nil {
			_ = sqlDB.Close()
			b.Fatalf("CreateBoardMount failed: %v", err)
		}
		_, th, op, err := svc.CreateThread(ctx, bbs.CreateThreadInput{
			BoardID: board.ID,
			GuildID: guildID,
			UserID:  userID,
			Title:   "Benchmark Thread",
			RawBody: "OP",
		})
		if err != nil {
			_ = sqlDB.Close()
			b.Fatalf("CreateThread failed: %v", err)
		}

		tm := &bbs.ThreadMirror{
			ID:              uuid.New(),
			ThreadID:        th.ID,
			BoardMountID:    mount.ID,
			GuildID:         guildID,
			DiscordThreadID: snowflake.ID(44001),
			SyncedUpToRes:   1,
		}
		opPM := &bbs.PostMirror{
			ID:               uuid.New(),
			PostID:           op.ID,
			ThreadID:         th.ID,
			ResNumber:        1,
			ThreadMirrorID:   tm.ID,
			GuildID:          guildID,
			DiscordMessageID: snowflake.ID(45001),
		}
		if err := store.CreateThreadAndPostMirror(ctx, tm, opPM); err != nil {
			_ = sqlDB.Close()
			b.Fatalf("CreateThreadAndPostMirror failed: %v", err)
		}

		b.StartTimer()
		for res := uint32(2); res <= 1000; res++ {
			if err := store.CreatePostMirror(ctx, &bbs.PostMirror{
				ID:               uuid.New(),
				PostID:           uuid.New(),
				ThreadID:         th.ID,
				ResNumber:        res,
				ThreadMirrorID:   tm.ID,
				GuildID:          guildID,
				DiscordMessageID: snowflake.ID(45000 + uint64(res)),
			}); err != nil {
				_ = sqlDB.Close()
				b.Fatalf("CreatePostMirror(%d) failed: %v", res, err)
			}
			callStart := time.Now()
			wm, err := store.AdvanceThreadMirrorSyncContiguous(ctx, tm.ID, res)
			callDur := time.Since(callStart)
			if err != nil {
				_ = sqlDB.Close()
				b.Fatalf("AdvanceThreadMirrorSyncContiguous(%d) failed: %v", res, err)
			}
			if wm != res {
				_ = sqlDB.Close()
				b.Fatalf("expected watermark %d, got %d", res, wm)
			}
			cumTotal += callDur
			switch res {
			case 100:
				n100Total += callDur
			case 500:
				n500Total += callDur
			case 1000:
				n1000Sum += callDur
			}
		}
		b.StopTimer()
		_ = sqlDB.Close()
	}

	if b.N > 0 {
		b.ReportMetric(float64(cumTotal.Microseconds())/float64(b.N)/1000.0, "cum_ms/op")
		b.ReportMetric(float64(n100Total.Microseconds())/float64(b.N), "n100_us/op")
		b.ReportMetric(float64(n500Total.Microseconds())/float64(b.N), "n500_us/op")
		b.ReportMetric(float64(n1000Sum.Microseconds())/float64(b.N), "n1000_us/op")
	}
}
