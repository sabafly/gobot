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
	"math"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/federation"
)

func makeTestEvent(boardID uuid.UUID, resNumber uint32) bbs.Event {
	return bbs.Event{
		Type:         bbs.EventPostCreated,
		BoardID:      boardID,
		ThreadID:     uuid.New(),
		PostID:       uuid.New(),
		Post:         &bbs.Post{ResNumber: resNumber, Body: "hello"},
		BackwardRefs: []uint32{1, 2},
		OriginPeer:   "origin-a",
		OccurredAt:   time.Unix(1700000000+int64(resNumber), 0).UTC(),
	}
}

func assertSeqs(t *testing.T, got []federation.WireEvent, want []uint64) {
	t.Helper()
	if len(got) != len(want) {
		gotSeqs := make([]uint64, len(got))
		for i, ev := range got {
			gotSeqs[i] = ev.Seq
		}
		t.Fatalf("replay length mismatch: got %d (%v), want %d (%v)", len(got), gotSeqs, len(want), want)
	}
	for i, w := range want {
		if got[i].Seq != w {
			t.Fatalf("replay[%d].Seq = %d, want %d", i, got[i].Seq, w)
		}
		if got[i].Post == nil || got[i].Post.ResNumber != uint32(w) {
			t.Fatalf("replay[%d].Post = %+v, want ResNumber=%d", i, got[i].Post, w)
		}
	}
}

func TestEventHubEmpty(t *testing.T) {
	hub := federation.NewEventHub(8)

	epoch, latest, replay, _, resync, unsub := hub.Subscribe(0, "")
	defer unsub()
	if epoch != hub.Epoch() {
		t.Fatalf("epoch = %q, want %q", epoch, hub.Epoch())
	}
	if latest != 0 {
		t.Fatalf("latestSeq = %d, want 0", latest)
	}
	if resync {
		t.Fatalf("resyncRequired = true, want false")
	}
	if replay != nil {
		t.Fatalf("replay = %v, want nil", replay)
	}

	_, _, replay2, _, resync2, unsub2 := hub.Subscribe(1, hub.Epoch())
	defer unsub2()
	if !resync2 {
		t.Fatalf("resyncRequired = false for afterSeq=1 on empty hub, want true")
	}
	if replay2 != nil {
		t.Fatalf("replay = %v, want nil", replay2)
	}
}

func TestEventHubWrapAroundAndReplayBoundaries(t *testing.T) {
	const bufSize = 5
	hub := federation.NewEventHub(bufSize)
	boardID := uuid.New()

	// Partially filled buffer: seqs [1, 2, 3].
	for i := uint32(1); i <= 3; i++ {
		hub.Publish(makeTestEvent(boardID, i))
	}

	_, latest, replay, _, resync, unsub := hub.Subscribe(0, hub.Epoch())
	unsub()
	if latest != 3 || resync {
		t.Fatalf("partial afterSeq=0: latest=%d resync=%v, want latest=3 resync=false", latest, resync)
	}
	assertSeqs(t, replay, []uint64{1, 2, 3})

	_, _, replay, _, resync, unsub = hub.Subscribe(2, hub.Epoch())
	unsub()
	if resync {
		t.Fatalf("partial afterSeq=2: resync=true, want false")
	}
	assertSeqs(t, replay, []uint64{3})

	_, _, replay, _, resync, unsub = hub.Subscribe(3, hub.Epoch())
	unsub()
	if resync || replay != nil {
		t.Fatalf("partial afterSeq=3: resync=%v replay=%v, want false and nil", resync, replay)
	}

	// Publish past capacity multiple times so head wraps around:
	// total 13 events -> buffer holds seqs [9, 10, 11, 12, 13], head = 13%5 = 3.
	for i := uint32(4); i <= 13; i++ {
		hub.Publish(makeTestEvent(boardID, i))
	}
	if got := hub.LatestSeq(); got != 13 {
		t.Fatalf("LatestSeq() = %d, want 13", got)
	}

	cases := []struct {
		name        string
		afterSeq    uint64
		clientEpoch string
		wantResync  bool
		wantSeqs    []uint64
		wantNil     bool
	}{
		{
			name:        "afterSeq zero replays full wrapped ring in order",
			afterSeq:    0,
			clientEpoch: hub.Epoch(),
			wantSeqs:    []uint64{9, 10, 11, 12, 13},
		},
		{
			name:        "afterSeq+1 equals oldest replays full wrapped ring",
			afterSeq:    8,
			clientEpoch: hub.Epoch(),
			wantSeqs:    []uint64{9, 10, 11, 12, 13},
		},
		{
			name:        "partial replay crossing wrap boundary",
			afterSeq:    9,
			clientEpoch: hub.Epoch(),
			wantSeqs:    []uint64{10, 11, 12, 13},
		},
		{
			name:        "partial replay starting at index 0 after wrap",
			afterSeq:    10,
			clientEpoch: hub.Epoch(),
			wantSeqs:    []uint64{11, 12, 13},
		},
		{
			name:        "partial replay within leading segment",
			afterSeq:    11,
			clientEpoch: hub.Epoch(),
			wantSeqs:    []uint64{12, 13},
		},
		{
			name:        "single newest event replay",
			afterSeq:    12,
			clientEpoch: hub.Epoch(),
			wantSeqs:    []uint64{13},
		},
		{
			name:        "caught up afterSeq equals latestSeq",
			afterSeq:    13,
			clientEpoch: hub.Epoch(),
			wantNil:     true,
		},
		{
			name:        "evicted event afterSeq+1 < oldest triggers resync",
			afterSeq:    7,
			clientEpoch: hub.Epoch(),
			wantResync:  true,
			wantNil:     true,
		},
		{
			name:        "future afterSeq > latestSeq triggers resync",
			afterSeq:    14,
			clientEpoch: hub.Epoch(),
			wantResync:  true,
			wantNil:     true,
		},
		{
			name:        "max uint64 afterSeq triggers resync without overflow",
			afterSeq:    math.MaxUint64,
			clientEpoch: hub.Epoch(),
			wantResync:  true,
			wantNil:     true,
		},
		{
			name:        "epoch mismatch triggers resync",
			afterSeq:    12,
			clientEpoch: "different-epoch",
			wantResync:  true,
			wantNil:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			epoch, latest, replay, _, resync, unsub := hub.Subscribe(tc.afterSeq, tc.clientEpoch)
			defer unsub()
			if epoch != hub.Epoch() {
				t.Fatalf("epoch = %q, want %q", epoch, hub.Epoch())
			}
			if latest != 13 {
				t.Fatalf("latestSeq = %d, want 13", latest)
			}
			if resync != tc.wantResync {
				t.Fatalf("resyncRequired = %v, want %v", resync, tc.wantResync)
			}
			if tc.wantNil {
				if replay != nil {
					t.Fatalf("replay = %v, want nil", replay)
				}
				return
			}
			assertSeqs(t, replay, tc.wantSeqs)
		})
	}
}

func TestEventHubBufferSizeOne(t *testing.T) {
	hub := federation.NewEventHub(1)
	boardID := uuid.New()

	hub.Publish(makeTestEvent(boardID, 1))
	hub.Publish(makeTestEvent(boardID, 2))
	hub.Publish(makeTestEvent(boardID, 3))

	// afterSeq == 0 -> replays [3]
	_, latest, replay, _, resync, unsub := hub.Subscribe(0, hub.Epoch())
	unsub()
	if latest != 3 || resync {
		t.Fatalf("afterSeq=0: latest=%d resync=%v", latest, resync)
	}
	assertSeqs(t, replay, []uint64{3})

	// afterSeq+1 == oldest (2+1 == 3) -> replays [3]
	_, _, replay, _, resync, unsub = hub.Subscribe(2, hub.Epoch())
	unsub()
	if resync {
		t.Fatalf("afterSeq=2: resync=true, want false")
	}
	assertSeqs(t, replay, []uint64{3})

	// afterSeq == h.seq (3) -> caught up, nil replay
	_, _, replay, _, resync, unsub = hub.Subscribe(3, hub.Epoch())
	unsub()
	if resync || replay != nil {
		t.Fatalf("afterSeq=3: resync=%v replay=%v, want false and nil", resync, replay)
	}

	// afterSeq+1 < oldest (1+1 < 3) -> resync
	_, _, replay, _, resync, unsub = hub.Subscribe(1, hub.Epoch())
	unsub()
	if !resync || replay != nil {
		t.Fatalf("afterSeq=1: resync=%v replay=%v, want true and nil", resync, replay)
	}

	// afterSeq > h.seq (4) -> resync
	_, _, replay, _, resync, unsub = hub.Subscribe(4, hub.Epoch())
	unsub()
	if !resync || replay != nil {
		t.Fatalf("afterSeq=4: resync=%v replay=%v, want true and nil", resync, replay)
	}
}

func TestEventHubLiveDeliveryAndSlowSubscriberEviction(t *testing.T) {
	hub := federation.NewEventHub(8)
	boardID := uuid.New()

	_, _, _, live, resync, unsub := hub.Subscribe(0, hub.Epoch())
	defer unsub()
	if resync {
		t.Fatalf("resyncRequired = true, want false")
	}

	hub.Publish(makeTestEvent(boardID, 1))
	select {
	case ev := <-live:
		if ev.Seq != 1 {
			t.Fatalf("live event seq = %d, want 1", ev.Seq)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for live event")
	}

	// Overflow slow subscriber channel (capacity 128) without draining.
	for i := uint32(2); i <= 200; i++ {
		hub.Publish(makeTestEvent(boardID, i))
	}

	// Draining should eventually observe channel close.
	closed := false
	for range 200 {
		if _, ok := <-live; !ok {
			closed = true
			break
		}
	}
	if !closed {
		t.Fatal("expected slow subscriber channel to be closed on overflow")
	}
}

func TestEventHubConcurrentPublishSubscribe(t *testing.T) {
	hub := federation.NewEventHub(64)
	boardID := uuid.New()

	var wg sync.WaitGroup
	const publishers = 4
	const eventsPerPub = 200
	const subscribers = 4
	const subscribesPerWorker = 100

	for p := range publishers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range eventsPerPub {
				hub.Publish(makeTestEvent(boardID, uint32(worker*eventsPerPub+i+1)))
			}
		}(p)
	}

	for range subscribers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var lastSeq uint64
			for i := range subscribesPerWorker {
				after := lastSeq
				if i%3 == 0 {
					after = 0
				}
				_, latest, replay, _, resync, unsub := hub.Subscribe(after, hub.Epoch())
				if !resync {
					for j := 1; j < len(replay); j++ {
						if replay[j].Seq != replay[j-1].Seq+1 {
							t.Errorf("non-contiguous replay seqs: %d -> %d", replay[j-1].Seq, replay[j].Seq)
						}
					}
					if len(replay) > 0 && replay[0].Seq <= after {
						t.Errorf("replay[0].Seq=%d <= afterSeq=%d", replay[0].Seq, after)
					}
					if len(replay) > 0 && replay[len(replay)-1].Seq != latest {
						t.Errorf("replay tail seq=%d != latest=%d", replay[len(replay)-1].Seq, latest)
					}
				}
				lastSeq = latest
				unsub()
			}
		}()
	}

	wg.Wait()
	if got, want := hub.LatestSeq(), uint64(publishers*eventsPerPub); got != want {
		t.Fatalf("LatestSeq() = %d, want %d", got, want)
	}
}

func BenchmarkEventHubPublishFullBuffer(b *testing.B) {
	hub := federation.NewEventHub(federation.DefaultEventBufferSize)
	boardID := uuid.New()
	ev := makeTestEvent(boardID, 1)

	// Fill buffer to steady state.
	for range federation.DefaultEventBufferSize {
		hub.Publish(ev)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		hub.Publish(ev)
	}
}

func BenchmarkEventHubSubscribe(b *testing.B) {
	hub := federation.NewEventHub(federation.DefaultEventBufferSize)
	boardID := uuid.New()

	// Fill and wrap the buffer so head is mid-slice (e.g. 512).
	const totalEvents = federation.DefaultEventBufferSize + 512
	for i := uint32(1); i <= totalEvents; i++ {
		hub.Publish(makeTestEvent(boardID, i))
	}
	epoch := hub.Epoch()
	latest := hub.LatestSeq()

	b.Run("CaughtUp", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_, _, replay, _, resync, unsub := hub.Subscribe(latest, epoch)
			if resync || len(replay) != 0 {
				b.Fatalf("unexpected resync=%v len=%d", resync, len(replay))
			}
			unsub()
		}
	})

	b.Run("PartialWrapReplay", func(b *testing.B) {
		// Replay the newest 1024 events, spanning the ring wrap boundary (head=512).
		afterSeq := latest - 1024
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_, _, replay, _, resync, unsub := hub.Subscribe(afterSeq, epoch)
			if resync || len(replay) != 1024 {
				b.Fatalf("unexpected resync=%v len=%d", resync, len(replay))
			}
			unsub()
		}
	})
}
