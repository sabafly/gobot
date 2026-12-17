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

package bbs_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/internal/bbs"
)

type countingBoardProvider struct {
	key              string
	boards           map[uuid.UUID]bbs.Board
	errOnGet         error
	delay            time.Duration
	getBoardCalls    atomic.Int64
	getBoardsCalls   atomic.Int64
	activeFetches    atomic.Int64
	maxActiveFetches atomic.Int64
}

func (p *countingBoardProvider) Key() string { return p.key }
func (p *countingBoardProvider) Capabilities() bbs.ProviderCapabilities {
	return bbs.ProviderCapabilities{}
}
func (p *countingBoardProvider) GetCategory(context.Context, uuid.UUID) (*bbs.Category, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) ListCategories(context.Context, bbs.CategoryFilter) ([]bbs.Category, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) CreateCategory(context.Context, bbs.CreateCategoryInput) (*bbs.Category, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) UpdateCategory(context.Context, uuid.UUID, bbs.UpdateCategoryInput) (*bbs.Category, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) DeleteCategory(context.Context, uuid.UUID) error {
	return bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) ListBoards(context.Context, bbs.BoardFilter) ([]bbs.Board, error) {
	out := make([]bbs.Board, 0, len(p.boards))
	for _, b := range p.boards {
		out = append(out, b)
	}
	return out, nil
}
func (p *countingBoardProvider) CreateBoard(context.Context, bbs.CreateBoardInput) (*bbs.Board, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) UpdateBoard(context.Context, uuid.UUID, bbs.UpdateBoardInput) (*bbs.Board, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) DeleteBoard(context.Context, uuid.UUID) error {
	return bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) GetThread(context.Context, uuid.UUID) (*bbs.Thread, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) ListThreads(context.Context, bbs.ThreadFilter) ([]bbs.Thread, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) CreateThread(context.Context, bbs.CreateThreadRecord) (*bbs.Thread, *bbs.Post, error) {
	return nil, nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) ArchiveThread(context.Context, uuid.UUID) (*bbs.Thread, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) ListStaleThreads(context.Context, time.Time) ([]bbs.Thread, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) GetPost(context.Context, uuid.UUID) (*bbs.Post, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) GetPostByNumber(context.Context, uuid.UUID, uint32) (*bbs.Post, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) ListPosts(context.Context, uuid.UUID, int, int) ([]bbs.Post, error) {
	return nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) CreatePost(context.Context, bbs.CreatePostRecord) (*bbs.Post, *bbs.Thread, error) {
	return nil, nil, bbs.ErrUnsupportedOperation
}
func (p *countingBoardProvider) AbonePost(context.Context, uuid.UUID, string) (*bbs.Post, error) {
	return nil, bbs.ErrUnsupportedOperation
}

func (p *countingBoardProvider) waitDelay(ctx context.Context) error {
	if p.delay <= 0 {
		return nil
	}
	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *countingBoardProvider) trackActive() func() {
	cur := p.activeFetches.Add(1)
	for {
		prev := p.maxActiveFetches.Load()
		if cur <= prev || p.maxActiveFetches.CompareAndSwap(prev, cur) {
			break
		}
	}
	return func() { p.activeFetches.Add(-1) }
}

func (p *countingBoardProvider) GetBoard(ctx context.Context, id uuid.UUID) (*bbs.Board, error) {
	p.getBoardCalls.Add(1)
	done := p.trackActive()
	defer done()
	if err := p.waitDelay(ctx); err != nil {
		return nil, err
	}
	if p.errOnGet != nil {
		return nil, p.errOnGet
	}
	b, ok := p.boards[id]
	if !ok {
		return nil, bbs.ErrNotFound
	}
	cp := b
	return &cp, nil
}

// batchCountingBoardProvider embeds countingBoardProvider and implements BatchBoardProvider.
type batchCountingBoardProvider struct {
	*countingBoardProvider
}

var _ bbs.BatchBoardProvider = (*batchCountingBoardProvider)(nil)

func (p *batchCountingBoardProvider) GetBoards(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bbs.Board, error) {
	p.getBoardsCalls.Add(1)
	done := p.trackActive()
	defer done()
	if err := p.waitDelay(ctx); err != nil {
		return nil, err
	}
	if p.errOnGet != nil {
		return nil, p.errOnGet
	}
	out := make(map[uuid.UUID]bbs.Board, len(ids))
	for _, id := range ids {
		if b, ok := p.boards[id]; ok {
			out[id] = b
		}
	}
	return out, nil
}

func TestService_GetBoardByProvider(t *testing.T) {
	ctx := context.Background()
	guildID := snowflake.ID(1001)

	nativeBoardID := uuid.New()
	remoteBoardID := uuid.New()

	nativeProv := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key: bbs.DefaultProviderKey,
			boards: map[uuid.UUID]bbs.Board{
				nativeBoardID: {ID: nativeBoardID, Name: "NativeLocal", Scope: bbs.ScopeLocal, GuildID: &guildID, ProviderKey: bbs.DefaultProviderKey},
			},
		},
	}
	remoteA := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key: "remote:peer-a",
			boards: map[uuid.UUID]bbs.Board{
				remoteBoardID: {ID: remoteBoardID, Name: "RemoteA", Scope: bbs.ScopeGlobal, ProviderKey: "remote:peer-a"},
			},
		},
	}
	remoteDown := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key:      "remote:peer-down",
			errOnGet: errors.New("connection refused"),
		},
	}

	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(nativeProv)
	reg.Register(remoteA)
	reg.Register(remoteDown)
	svc := bbs.NewService(reg, nil, nil, nil, nil)

	// Direct routing to remoteA must not probe native or remoteDown.
	got, err := svc.GetBoardByProvider(ctx, "remote:peer-a", remoteBoardID)
	if err != nil {
		t.Fatalf("GetBoardByProvider(remote:peer-a) failed: %v", err)
	}
	if got.ID != remoteBoardID {
		t.Fatalf("expected board %s, got %s", remoteBoardID, got.ID)
	}
	if nativeProv.getBoardCalls.Load() != 0 {
		t.Fatalf("expected 0 native probes, got %d", nativeProv.getBoardCalls.Load())
	}
	if remoteDown.getBoardCalls.Load() != 0 {
		t.Fatalf("expected 0 remoteDown probes, got %d", remoteDown.getBoardCalls.Load())
	}
	if remoteA.getBoardCalls.Load() != 1 {
		t.Fatalf("expected 1 remoteA GetBoard call, got %d", remoteA.getBoardCalls.Load())
	}

	// Empty providerKey falls back to Service.GetBoard.
	gotFallback, err := svc.GetBoardByProvider(ctx, "", remoteBoardID)
	if err != nil {
		t.Fatalf("GetBoardByProvider empty key fallback failed: %v", err)
	}
	if gotFallback.ID != remoteBoardID {
		t.Fatalf("expected board %s on fallback, got %s", remoteBoardID, gotFallback.ID)
	}

	// Unknown provider key returns ErrProviderNotFound.
	if _, err := svc.GetBoardByProvider(ctx, "remote:unknown", remoteBoardID); !errors.Is(err, bbs.ErrProviderNotFound) {
		t.Fatalf("expected ErrProviderNotFound, got %v", err)
	}

	// Remote provider failure wraps ErrFederationUnavailable.
	if _, err := svc.GetBoardByProvider(ctx, "remote:peer-down", uuid.New()); !errors.Is(err, bbs.ErrFederationUnavailable) {
		t.Fatalf("expected ErrFederationUnavailable, got %v", err)
	}
}

func TestService_GetBoardsByMounts_MixedProviders_Fallback_And_FaultIsolation(t *testing.T) {
	ctx := context.Background()
	guildID := snowflake.ID(2002)

	nativeLocalID := uuid.New()
	nativeGlobalID := uuid.New()
	remoteAID1 := uuid.New()
	remoteAID2 := uuid.New()
	remoteBID := uuid.New()
	remoteDownBoardID := uuid.New()
	unkeyedBoardID := uuid.New()

	nativeProv := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key: bbs.DefaultProviderKey,
			boards: map[uuid.UUID]bbs.Board{
				nativeLocalID:  {ID: nativeLocalID, Name: "Local", Scope: bbs.ScopeLocal, GuildID: &guildID, ProviderKey: bbs.DefaultProviderKey},
				nativeGlobalID: {ID: nativeGlobalID, Name: "NativeGlobal", Scope: bbs.ScopeGlobal, ProviderKey: bbs.DefaultProviderKey},
				unkeyedBoardID: {ID: unkeyedBoardID, Name: "LegacyUnkeyed", Scope: bbs.ScopeLocal, GuildID: &guildID, ProviderKey: bbs.DefaultProviderKey},
			},
		},
	}
	remoteA := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key: "remote:peer-a",
			boards: map[uuid.UUID]bbs.Board{
				remoteAID1: {ID: remoteAID1, Name: "RemoteA1", Scope: bbs.ScopeGlobal, ProviderKey: "remote:peer-a"},
				remoteAID2: {ID: remoteAID2, Name: "RemoteA2", Scope: bbs.ScopeGlobal, ProviderKey: "remote:peer-a"},
			},
		},
	}
	// Non-BatchBoardProvider remote to verify optional interface fallback.
	remoteBNonBatch := &countingBoardProvider{
		key: "remote:peer-b",
		boards: map[uuid.UUID]bbs.Board{
			remoteBID: {ID: remoteBID, Name: "RemoteB", Scope: bbs.ScopeGlobal, ProviderKey: "remote:peer-b"},
		},
	}
	remoteDown := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key:      "remote:peer-down",
			errOnGet: errors.New("dial tcp: connection refused"),
		},
	}
	remoteUnmounted := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key: "remote:peer-unmounted",
		},
	}

	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	reg.Register(nativeProv)
	reg.Register(remoteA)
	reg.Register(remoteBNonBatch)
	reg.Register(remoteDown)
	reg.Register(remoteUnmounted)
	svc := bbs.NewService(reg, nil, nil, nil, nil)

	mounts := []bbs.BoardMount{
		{BoardID: nativeLocalID, ProviderKey: bbs.DefaultProviderKey},
		{BoardID: nativeGlobalID, ProviderKey: bbs.DefaultProviderKey},
		{BoardID: remoteAID1, ProviderKey: "remote:peer-a"},
		{BoardID: remoteAID2, ProviderKey: "remote:peer-a"},
		{BoardID: remoteAID1, ProviderKey: "remote:peer-a"}, // duplicate
		{BoardID: remoteBID, ProviderKey: "remote:peer-b"},
		{BoardID: remoteDownBoardID, ProviderKey: "remote:peer-down"},
		{BoardID: uuid.New(), ProviderKey: "remote:removed-peer"},
		{BoardID: unkeyedBoardID, ProviderKey: ""},
	}

	got, err := svc.GetBoardsByMounts(ctx, mounts)
	if err != nil {
		t.Fatalf("GetBoardsByMounts failed: %v", err)
	}

	for _, wantID := range []uuid.UUID{nativeLocalID, nativeGlobalID, remoteAID1, remoteAID2, remoteBID, unkeyedBoardID} {
		if _, ok := got[wantID]; !ok {
			t.Fatalf("expected board %s in result map, got keys=%d", wantID, len(got))
		}
	}
	if _, ok := got[remoteDownBoardID]; ok {
		t.Fatalf("did not expect board from down peer in result")
	}

	// Verify call counts: 1 batch call on native, 1 batch call on remoteA, 1 GetBoard on non-batch remoteB,
	// 0 calls on unmounted remote.
	if nativeProv.getBoardsCalls.Load() != 1 {
		t.Fatalf("expected 1 native GetBoards call, got %d", nativeProv.getBoardsCalls.Load())
	}
	if remoteA.getBoardsCalls.Load() != 1 || remoteA.getBoardCalls.Load() != 0 {
		t.Fatalf("expected remoteA 1 GetBoards / 0 GetBoard, got %d / %d", remoteA.getBoardsCalls.Load(), remoteA.getBoardCalls.Load())
	}
	if remoteBNonBatch.getBoardCalls.Load() != 1 {
		t.Fatalf("expected remoteB 1 GetBoard fallback call, got %d", remoteBNonBatch.getBoardCalls.Load())
	}
	if remoteUnmounted.getBoardsCalls.Load() != 0 || remoteUnmounted.getBoardCalls.Load() != 0 {
		t.Fatalf("expected 0 calls to unmounted remote, got GetBoards=%d GetBoard=%d",
			remoteUnmounted.getBoardsCalls.Load(), remoteUnmounted.getBoardCalls.Load())
	}
}

func TestService_GetBoardsByMounts_ParallelRemoteExecution_And_ContextCancellation(t *testing.T) {
	// 3 healthy remotes (each 40ms) + 1 stalled remote (5s) with a 120ms context deadline.
	// Healthy remotes should run in parallel and complete well before the 120ms deadline,
	// while the stalled remote cancels cleanly without blocking healthy results.
	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	nativeProv := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key:    bbs.DefaultProviderKey,
			boards: map[uuid.UUID]bbs.Board{},
		},
	}
	reg.Register(nativeProv)

	var mounts []bbs.BoardMount
	var healthyIDs []uuid.UUID
	for i := range 3 {
		id := uuid.New()
		key := fmt.Sprintf("remote:healthy-%d", i)
		p := &batchCountingBoardProvider{
			countingBoardProvider: &countingBoardProvider{
				key:   key,
				delay: 40 * time.Millisecond,
				boards: map[uuid.UUID]bbs.Board{
					id: {ID: id, Name: key, Scope: bbs.ScopeGlobal, ProviderKey: key},
				},
			},
		}
		reg.Register(p)
		mounts = append(mounts, bbs.BoardMount{BoardID: id, ProviderKey: key})
		healthyIDs = append(healthyIDs, id)
	}

	stalledID := uuid.New()
	stalled := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key:   "remote:stalled",
			delay: 5 * time.Second,
			boards: map[uuid.UUID]bbs.Board{
				stalledID: {ID: stalledID, Name: "Stalled", Scope: bbs.ScopeGlobal, ProviderKey: "remote:stalled"},
			},
		},
	}
	reg.Register(stalled)
	mounts = append(mounts, bbs.BoardMount{BoardID: stalledID, ProviderKey: "remote:stalled"})

	svc := bbs.NewService(reg, nil, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	start := time.Now()
	got, err := svc.GetBoardsByMounts(ctx, mounts)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("GetBoardsByMounts failed: %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected cancellation to abort stalled remote promptly, took %v", elapsed)
	}
	for _, id := range healthyIDs {
		if _, ok := got[id]; !ok {
			t.Fatalf("expected healthy remote board %s to resolve despite stalled peer", id)
		}
	}
	if _, ok := got[stalledID]; ok {
		t.Fatalf("did not expect stalled remote board to resolve after deadline")
	}
}

func BenchmarkBoardResolution_LegacySequentialVsBatch(b *testing.B) {
	const (
		nativeMountsCount = 10
		remotePeersCount  = 4
		boardsPerRemote   = 3
	)

	reg := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	nativeBoards := make(map[uuid.UUID]bbs.Board, nativeMountsCount)
	var mounts []bbs.BoardMount
	for i := range nativeMountsCount {
		id := uuid.New()
		nativeBoards[id] = bbs.Board{ID: id, Name: fmt.Sprintf("Native-%d", i), Scope: bbs.ScopeLocal, ProviderKey: bbs.DefaultProviderKey}
		mounts = append(mounts, bbs.BoardMount{BoardID: id, ProviderKey: bbs.DefaultProviderKey})
	}
	nativeProv := &batchCountingBoardProvider{
		countingBoardProvider: &countingBoardProvider{
			key:    bbs.DefaultProviderKey,
			delay:  200 * time.Microsecond,
			boards: nativeBoards,
		},
	}
	reg.Register(nativeProv)

	remotes := make([]*batchCountingBoardProvider, 0, remotePeersCount)
	for pIdx := range remotePeersCount {
		key := fmt.Sprintf("remote:peer-%d", pIdx)
		rb := make(map[uuid.UUID]bbs.Board, boardsPerRemote)
		for j := range boardsPerRemote {
			id := uuid.New()
			rb[id] = bbs.Board{ID: id, Name: fmt.Sprintf("Remote-%d-%d", pIdx, j), Scope: bbs.ScopeGlobal, ProviderKey: key}
			mounts = append(mounts, bbs.BoardMount{BoardID: id, ProviderKey: key})
		}
		rp := &batchCountingBoardProvider{
			countingBoardProvider: &countingBoardProvider{
				key:    key,
				delay:  1 * time.Millisecond,
				boards: rb,
			},
		}
		reg.Register(rp)
		remotes = append(remotes, rp)
	}

	svc := bbs.NewService(reg, nil, nil, nil, nil)
	ctx := context.Background()

	b.Run("LegacySequentialGetBoard", func(b *testing.B) {
		nativeProv.getBoardCalls.Store(0)
		for _, rp := range remotes {
			rp.getBoardCalls.Store(0)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for _, m := range mounts {
				if _, err := svc.GetBoard(ctx, m.BoardID); err != nil {
					b.Fatalf("GetBoard failed: %v", err)
				}
			}
		}
		b.StopTimer()
		var remoteProbes int64
		for _, rp := range remotes {
			remoteProbes += rp.getBoardCalls.Load()
		}
		b.ReportMetric(float64(nativeProv.getBoardCalls.Load())/float64(b.N), "native_calls/op")
		b.ReportMetric(float64(remoteProbes)/float64(b.N), "remote_probes/op")
	})

	b.Run("BatchGetBoardsByMounts", func(b *testing.B) {
		nativeProv.getBoardsCalls.Store(0)
		nativeProv.getBoardCalls.Store(0)
		for _, rp := range remotes {
			rp.getBoardsCalls.Store(0)
			rp.getBoardCalls.Store(0)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, err := svc.GetBoardsByMounts(ctx, mounts)
			if err != nil {
				b.Fatalf("GetBoardsByMounts failed: %v", err)
			}
			if len(got) != len(mounts) {
				b.Fatalf("expected %d boards, got %d", len(mounts), len(got))
			}
		}
		b.StopTimer()
		var remoteCalls int64
		for _, rp := range remotes {
			remoteCalls += rp.getBoardsCalls.Load() + rp.getBoardCalls.Load()
		}
		b.ReportMetric(float64(nativeProv.getBoardsCalls.Load())/float64(b.N), "native_calls/op")
		b.ReportMetric(float64(remoteCalls)/float64(b.N), "remote_calls/op")
	})
}

// Keep sync import used even if test helpers are refactored.
var _ sync.Locker = (*sync.Mutex)(nil)
