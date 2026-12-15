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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/internal/bbs"
)

func newTestOriginSSEHarness(tb testing.TB, hub *EventHub) (*httptest.Server, *RemoteProvider, *bbs.Service, *atomic.Int32) {
	tb.Helper()
	store := newSubscriberTestStore(tb)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	srv, err := NewServer(ServerDeps{
		Config: ServerConfig{
			Enabled:   true,
			PublicURL: "http://127.0.0.1:18090",
			Peers: []PeerConfig{
				{ID: "peer-a", Name: "Peer A", Token: "tok"},
			},
		},
		Service: svc,
		Hub:     hub,
	})
	if err != nil {
		tb.Fatalf("NewServer failed: %v", err)
	}

	var resyncFrames atomic.Int32
	baseHandler := srv.Handler()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/bbs/federation/events" {
			spy := &resyncSpyWriter{ResponseWriter: w, resyncCount: &resyncFrames}
			baseHandler.ServeHTTP(spy, r)
			return
		}
		baseHandler.ServeHTTP(w, r)
	}))
	tb.Cleanup(func() {
		origin.CloseClientConnections()
		origin.Close()
	})

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{
			Key:     "prod",
			Label:   "Prod",
			BaseURL: origin.URL,
			Token:   "tok",
		},
		Store: store,
	})
	if err != nil {
		tb.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)
	return origin, rp, svc, &resyncFrames
}

type resyncSpyWriter struct {
	http.ResponseWriter
	resyncCount *atomic.Int32
}

func (w *resyncSpyWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "event: resync") {
		w.resyncCount.Add(1)
	}
	return w.ResponseWriter.Write(p)
}

func (w *resyncSpyWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestSubscriber_SSEBurst256NoOverflowUnderSlowSyncer(t *testing.T) {
	hub := NewEventHub(DefaultEventBufferSize)
	_, rp, svc, resyncFrames := newTestOriginSSEHarness(t, hub)

	const burstCount = 256
	const simulatedRestLatency = 50 * time.Millisecond

	sub := NewSubscriber(rp, svc, nil)
	sub.mu.Lock()
	sub.lastEpoch = hub.Epoch()
	sub.lastSeq = 0
	sub.needSync = false
	sub.mu.Unlock()

	var (
		mu             sync.Mutex
		processedSeqs  []uint64
		firstProcessed = make(chan struct{})
		onceFirst      sync.Once
	)
	sub.eventHandler = func(ctx context.Context, _ *bot.Client, we WireEvent) {
		onceFirst.Do(func() { close(firstProcessed) })
		timer := time.NewTimer(simulatedRestLatency)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		mu.Lock()
		processedSeqs = append(processedSeqs, we.Seq)
		mu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan bool, 1)
	go func() {
		done <- sub.connectOnce(ctx, nil)
	}()

	// Wait until the SSE subscriber is registered in EventHub.
	deadline := time.Now().Add(5 * time.Second)
	for {
		hub.mu.RLock()
		n := len(hub.subs)
		hub.mu.RUnlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for subscriber to register with EventHub")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Publish a 256-event burst at ~2000 events/sec (100x faster than the 50ms Discord REST latency,
	// which would overflow EventHub's 128-event buffer under synchronous dispatch, while giving the
	// local HTTP server goroutine time to serialize and write SSE frames).
	boardID := uuid.New()
	threadID := uuid.New()
	for i := range burstCount {
		hub.Publish(bbs.Event{
			Type:     bbs.EventPostCreated,
			BoardID:  boardID,
			ThreadID: threadID,
			PostID:   uuid.New(),
			Post:     &bbs.Post{ResNumber: uint32(i + 1)},
		})
		time.Sleep(500 * time.Microsecond)
	}

	// Wait for the worker to start processing the first event and for EventHub's channel to drain completely.
	select {
	case <-firstProcessed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker to start processing events")
	}

	drainDeadline := time.Now().Add(5 * time.Second)
	for {
		hub.mu.RLock()
		subCount := len(hub.subs)
		maxQueued := 0
		for _, hs := range hub.subs {
			if len(hs.ch) > maxQueued {
				maxQueued = len(hs.ch)
			}
		}
		hub.mu.RUnlock()
		if subCount == 0 {
			t.Fatalf("subscriber was unexpectedly disconnected from EventHub (resync frames=%d)", resyncFrames.Load())
		}
		if maxQueued == 0 {
			break
		}
		if time.Now().After(drainDeadline) {
			t.Fatalf("timed out waiting for SSE reader to drain EventHub channel (remaining=%d)", maxQueued)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Give the worker enough time to finish at least 3 events and advance the cursor.
	orderDeadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(processedSeqs)
		mu.Unlock()
		sub.mu.Lock()
		curLastSeq := sub.lastSeq
		sub.mu.Unlock()
		if n >= 3 && curLastSeq >= 3 {
			break
		}
		if time.Now().After(orderDeadline) {
			t.Fatalf("timed out waiting for worker to complete events, got processed=%d lastSeq=%d", n, curLastSeq)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if gotResync := resyncFrames.Load(); gotResync != 0 {
		t.Fatalf("expected 0 overflow resync frames from EventHub, got %d", gotResync)
	}

	// Cancel context and verify connectOnce exits cleanly without hanging or leaking the worker.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for connectOnce to exit after ctx cancellation")
	}

	mu.Lock()
	seqs := append([]uint64(nil), processedSeqs...)
	mu.Unlock()
	for i, seq := range seqs {
		want := uint64(i + 1)
		if seq != want {
			t.Fatalf("expected strict FIFO order at idx %d: want seq %d, got %d (all=%v)", i, want, seq, seqs)
		}
	}

	lastCompleted := seqs[len(seqs)-1]
	sub.mu.Lock()
	gotLastSeq := sub.lastSeq
	sub.mu.Unlock()
	// Because connectOnce intentionally skips advancing lastSeq if workerCtx is cancelled
	// after eventHandler returns, gotLastSeq may trail lastCompleted by at most 1 when
	// cancel() races with the final completed event.
	if gotLastSeq < 3 || gotLastSeq > lastCompleted || gotLastSeq < lastCompleted-1 {
		t.Fatalf("expected lastSeq in [%d, %d] (and >= 3) after cancellation, got %d", lastCompleted-1, lastCompleted, gotLastSeq)
	}
}

func TestSubscriber_FIFODrainAndCursorAdvancementAfterCompletion(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	const totalEvents = 20
	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-1",
				LatestSeq:       0,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case "/api/v1/bbs/federation/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-1\",\"latest_seq\":0}\n\n"))
			for i := 1; i <= totalEvents; i++ {
				we := WireEvent{
					Seq:     uint64(i),
					Epoch:   "epoch-1",
					Type:    bbs.EventPostCreated,
					BoardID: uuid.New(),
				}
				b, _ := json.Marshal(we)
				_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", i, we.Type, b)
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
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

	sub := NewSubscriber(rp, svc, nil)
	sub.mu.Lock()
	sub.lastEpoch = "epoch-1"
	sub.lastSeq = 0
	sub.needSync = false
	sub.mu.Unlock()

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var (
		mu        sync.Mutex
		processed []uint64
	)
	sub.eventHandler = func(ctx context.Context, _ *bot.Client, we WireEvent) {
		if we.Seq == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		mu.Lock()
		processed = append(processed, we.Seq)
		mu.Unlock()
	}

	done := make(chan bool, 1)
	go func() {
		done <- sub.connectOnce(context.Background(), nil)
	}()

	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event 1 to start")
	}

	// While event 1 is still in-flight, lastSeq must NOT have advanced.
	sub.mu.Lock()
	inFlightSeq := sub.lastSeq
	sub.mu.Unlock()
	if inFlightSeq != 0 {
		t.Fatalf("expected lastSeq=0 while event 1 is still in-flight, got %d", inFlightSeq)
	}

	close(releaseFirst)

	var connectedCleanly bool
	select {
	case connectedCleanly = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for connectOnce to drain and return")
	}
	if !connectedCleanly {
		t.Fatal("expected connectOnce to return true on clean stream close")
	}

	mu.Lock()
	got := append([]uint64(nil), processed...)
	mu.Unlock()
	if len(got) != totalEvents {
		t.Fatalf("expected %d processed events after clean drain, got %d", totalEvents, len(got))
	}
	for i, seq := range got {
		if seq != uint64(i+1) {
			t.Fatalf("expected FIFO seq %d at idx %d, got %d", i+1, i, seq)
		}
	}

	sub.mu.Lock()
	finalSeq := sub.lastSeq
	finalEpoch := sub.lastEpoch
	sub.mu.Unlock()
	if finalSeq != totalEvents || finalEpoch != "epoch-1" {
		t.Fatalf("expected lastSeq=%d lastEpoch=epoch-1, got seq=%d epoch=%q", totalEvents, finalSeq, finalEpoch)
	}
}

func TestSubscriber_QueueFullTriggersResyncAndBackoff(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	firstStarted := make(chan struct{})
	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-1",
				LatestSeq:       0,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case "/api/v1/bbs/federation/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-1\",\"latest_seq\":0}\n\n"))
			writeEvent := func(seq uint64) {
				we := WireEvent{
					Seq:     seq,
					Epoch:   "epoch-1",
					Type:    bbs.EventPostCreated,
					BoardID: uuid.New(),
				}
				b, _ := json.Marshal(we)
				_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, we.Type, b)
			}
			writeEvent(1)
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-firstStarted:
			case <-r.Context().Done():
				return
			}
			for i := uint64(2); i <= 12; i++ {
				writeEvent(i)
			}
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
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

	sub := NewSubscriber(rp, svc, nil)
	sub.eventQueueSize = 4
	sub.mu.Lock()
	sub.lastEpoch = "epoch-1"
	sub.lastSeq = 0
	sub.needSync = false
	sub.mu.Unlock()

	var workerExited atomic.Bool
	sub.eventHandler = func(ctx context.Context, _ *bot.Client, we WireEvent) {
		if we.Seq == 1 {
			close(firstStarted)
		}
		// Simulate a stalled Discord REST call that respects context cancellation.
		<-ctx.Done()
		workerExited.Store(true)
	}

	connectedCleanly := sub.connectOnce(context.Background(), nil)
	if connectedCleanly {
		t.Fatal("expected connectOnce to return false when bounded queue overflows")
	}
	if !workerExited.Load() {
		t.Fatal("expected worker goroutine to exit before connectOnce returned")
	}

	sub.mu.Lock()
	gotNeedSync := sub.needSync
	gotLastSeq := sub.lastSeq
	sub.mu.Unlock()
	if !gotNeedSync {
		t.Fatal("expected needSync=true after queue saturation")
	}
	if gotLastSeq != 0 {
		t.Fatalf("expected lastSeq=0 for cancelled in-flight event, got %d", gotLastSeq)
	}
}

func TestSubscriber_ResyncEventCancelsPendingWorkerWork(t *testing.T) {
	store := newSubscriberTestStore(t)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	firstStarted := make(chan struct{})
	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/bbs/federation/capabilities":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(CapabilitiesResponse{
				ProtocolVersion: ProtocolVersion,
				InstanceEpoch:   "epoch-1",
				LatestSeq:       0,
				PeerID:          "peer-a",
				PolicyVersion:   "2026-01-01",
			})
		case "/api/v1/bbs/federation/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("event: ready\ndata: {\"epoch\":\"epoch-1\",\"latest_seq\":0}\n\n"))
			for i := 1; i <= 5; i++ {
				we := WireEvent{
					Seq:     uint64(i),
					Epoch:   "epoch-1",
					Type:    bbs.EventPostCreated,
					BoardID: uuid.New(),
				}
				b, _ := json.Marshal(we)
				_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", i, we.Type, b)
			}
			if flusher != nil {
				flusher.Flush()
			}
			// Wait until worker is actively processing event 1, then send resync.
			select {
			case <-firstStarted:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte("event: resync\ndata: {\"epoch\":\"epoch-1\",\"latest_seq\":50,\"reason\":\"overflow\"}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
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

	sub := NewSubscriber(rp, svc, nil)
	sub.mu.Lock()
	sub.lastEpoch = "epoch-1"
	sub.lastSeq = 0
	sub.needSync = false
	sub.mu.Unlock()

	var (
		handledCount atomic.Int32
		workerExited atomic.Bool
	)
	sub.eventHandler = func(ctx context.Context, _ *bot.Client, we WireEvent) {
		handledCount.Add(1)
		if we.Seq == 1 {
			close(firstStarted)
			<-ctx.Done()
			workerExited.Store(true)
		}
	}

	connectedCleanly := sub.connectOnce(context.Background(), nil)
	if connectedCleanly {
		t.Fatal("expected connectOnce to return false on resync event")
	}
	if !workerExited.Load() {
		t.Fatal("expected worker to be cancelled and exit before connectOnce returned")
	}
	if got := handledCount.Load(); got != 1 {
		t.Fatalf("expected pending queued events 2..5 to be cancelled without processing, handled=%d", got)
	}

	sub.mu.Lock()
	gotNeedSync := sub.needSync
	sub.mu.Unlock()
	if !gotNeedSync {
		t.Fatal("expected needSync=true after resync event")
	}
}

func setupResyncBenchmarkEnv(
	tb testing.TB,
	boardCount int,
	mountsPerBoard int,
	mirroredThreadsPerBoard int,
	unmirroredThreadsPerBoard int,
	httpLatency time.Duration,
) (*Subscriber, *atomic.Int32, *atomic.Int32, *atomic.Int32) {
	tb.Helper()
	store := newSubscriberTestStore(tb)
	reg := bbs.NewProviderRegistry(store.Key())
	reg.Register(store)
	svc := bbs.NewService(reg, store, bbs.NewIdentityGenerator([]byte("test-secret-key-32-bytes-long!!!")), bbs.NewPolicyManager(bbs.PolicyConfig{}), nil)

	boards := make(map[uuid.UUID]bbs.Board, boardCount)
	threads := make(map[uuid.UUID]bbs.Thread)
	activeByBoard := make(map[uuid.UUID][]bbs.Thread, boardCount)
	boardOrder := make([]uuid.UUID, 0, boardCount)

	now := time.Now().UTC()
	for b := range boardCount {
		bID := uuid.New()
		boardOrder = append(boardOrder, bID)
		boards[bID] = bbs.Board{
			ID:    bID,
			Scope: bbs.ScopeGlobal,
			Name:  fmt.Sprintf("Board-%d", b),
		}
		for tIdx := range mirroredThreadsPerBoard {
			tID := uuid.New()
			threads[tID] = bbs.Thread{
				ID:        tID,
				BoardID:   bID,
				Title:     fmt.Sprintf("Mirrored-%d-%d", b, tIdx),
				Status:    bbs.ThreadStatusActive,
				CreatedAt: now.Add(-time.Hour),
			}
		}
		for tIdx := range unmirroredThreadsPerBoard {
			tID := uuid.New()
			th := bbs.Thread{
				ID:        tID,
				BoardID:   bID,
				Title:     fmt.Sprintf("New-%d-%d", b, tIdx),
				Status:    bbs.ThreadStatusActive,
				CreatedAt: now.Add(time.Minute),
			}
			threads[tID] = th
			activeByBoard[bID] = append(activeByBoard[bID], th)
		}
	}

	var (
		getBoardCalls atomic.Int32
		inFlight      atomic.Int32
		maxInFlight   atomic.Int32
	)
	trackConcurrency := func() func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		return func() { inFlight.Add(-1) }
	}

	fakeOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done := trackConcurrency()
		defer done()
		if httpLatency > 0 {
			time.Sleep(httpLatency)
		}

		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case strings.HasPrefix(path, "/api/v1/bbs/federation/boards/") && strings.HasSuffix(path, "/threads"):
			rawID := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/bbs/federation/boards/"), "/threads")
			bID, _ := uuid.Parse(rawID)
			_ = json.NewEncoder(w).Encode(ThreadListResponse{Threads: activeByBoard[bID]})
		case strings.HasPrefix(path, "/api/v1/bbs/federation/boards/"):
			getBoardCalls.Add(1)
			rawID := strings.TrimPrefix(path, "/api/v1/bbs/federation/boards/")
			bID, _ := uuid.Parse(rawID)
			b, ok := boards[bID]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(b)
		case strings.HasPrefix(path, "/api/v1/bbs/federation/threads/") && strings.HasSuffix(path, "/posts"):
			_ = json.NewEncoder(w).Encode(PostListResponse{Posts: []bbs.Post{
				{ID: uuid.New(), ResNumber: 1, Body: "first"},
				{ID: uuid.New(), ResNumber: 2, Body: "second"},
			}})
		case strings.HasPrefix(path, "/api/v1/bbs/federation/threads/"):
			rawID := strings.TrimPrefix(path, "/api/v1/bbs/federation/threads/")
			tID, _ := uuid.Parse(rawID)
			th, ok := threads[tID]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(th)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	tb.Cleanup(fakeOrigin.Close)

	rp, err := NewRemoteProvider(RemoteProviderDeps{
		Config: RemoteConfig{Key: "prod", Label: "Prod", BaseURL: fakeOrigin.URL, Token: "tok"},
		Store:  store,
	})
	if err != nil {
		tb.Fatalf("NewRemoteProvider failed: %v", err)
	}
	reg.Register(rp)

	ctx := context.Background()
	var guildSeq uint64 = 1000
	var chanSeq uint64 = 2000
	var discordThreadSeq uint64 = 3000
	for _, bID := range boardOrder {
		// Collect mirrored thread IDs for this board.
		var mirroredIDs []uuid.UUID
		for tID, th := range threads {
			if th.BoardID == bID && th.CreatedAt.Before(now) {
				mirroredIDs = append(mirroredIDs, tID)
			}
		}
		for range mountsPerBoard {
			guildSeq++
			chanSeq++
			mount := &bbs.BoardMount{
				BoardID:     bID,
				ProviderKey: rp.Key(),
				GuildID:     snowflake.ID(guildSeq),
				ChannelID:   snowflake.ID(chanSeq),
				Active:      true,
				CreatedAt:   now,
			}
			if err := store.CreateBoardMount(ctx, mount); err != nil {
				tb.Fatalf("CreateBoardMount failed: %v", err)
			}
			for _, tID := range mirroredIDs {
				discordThreadSeq++
				if err := store.CreateThreadMirror(ctx, &bbs.ThreadMirror{
					BoardMountID:    mount.ID,
					ThreadID:        tID,
					DiscordThreadID: snowflake.ID(discordThreadSeq),
					SyncedUpToRes:   1,
				}); err != nil {
					tb.Fatalf("CreateThreadMirror failed: %v", err)
				}
			}
		}
	}

	sub := NewSubscriber(rp, svc, nil)
	return sub, &getBoardCalls, &maxInFlight, &inFlight
}

func TestSubscriber_ResyncMountedBoardsDeduplicatesAndRunsConcurrently(t *testing.T) {
	// 2 boards x 3 mounts each = 6 mounts total; 4 mirrored + 2 unmirrored threads per board = 12 threads total.
	const (
		boardsCount       = 2
		mountsPerBoard    = 3
		mirroredPerBoard  = 4
		unmirroredPerBrd  = 2
		simulatedLatency  = 20 * time.Millisecond
		targetConcurrency = 4
	)

	subSerial, getBoardSerial, maxInFlightSerial, _ := setupResyncBenchmarkEnv(
		t, boardsCount, mountsPerBoard, mirroredPerBoard, unmirroredPerBrd, simulatedLatency,
	)
	subSerial.resyncConcurrency = 1
	startSerial := time.Now()
	if err := subSerial.resyncMountedBoards(context.Background(), nil, nil); err != nil {
		t.Fatalf("serial resyncMountedBoards failed: %v", err)
	}
	serialDur := time.Since(startSerial)

	subConcurrent, getBoardConcurrent, maxInFlightConcurrent, _ := setupResyncBenchmarkEnv(
		t, boardsCount, mountsPerBoard, mirroredPerBoard, unmirroredPerBrd, simulatedLatency,
	)
	subConcurrent.resyncConcurrency = targetConcurrency
	startConcurrent := time.Now()
	if err := subConcurrent.resyncMountedBoards(context.Background(), nil, nil); err != nil {
		t.Fatalf("concurrent resyncMountedBoards failed: %v", err)
	}
	concurrentDur := time.Since(startConcurrent)

	// Verify GetBoard deduplication: 2 unique boards across 6 mounts => 2 GetBoard calls.
	if got := getBoardSerial.Load(); got != boardsCount {
		t.Fatalf("serial: expected GetBoard called %d times (deduplicated across %d mounts), got %d",
			boardsCount, boardsCount*mountsPerBoard, got)
	}
	if got := getBoardConcurrent.Load(); got != boardsCount {
		t.Fatalf("concurrent: expected GetBoard called %d times (deduplicated across %d mounts), got %d",
			boardsCount, boardsCount*mountsPerBoard, got)
	}
	if got := maxInFlightSerial.Load(); got != 1 {
		t.Fatalf("serial: expected max in-flight=1, got %d", got)
	}
	if got := maxInFlightConcurrent.Load(); got <= 1 || got > targetConcurrency {
		t.Fatalf("concurrent: expected 1 < maxInFlight <= %d, got %d", targetConcurrency, got)
	}
	if concurrentDur >= serialDur {
		t.Fatalf("expected concurrent resync (%v) to be faster than serial resync (%v)", concurrentDur, serialDur)
	}
	t.Logf("resyncMountedBoards: serial=%v (maxInFlight=%d) vs concurrent(4)=%v (maxInFlight=%d), speedup=%.2fx",
		serialDur, maxInFlightSerial.Load(), concurrentDur, maxInFlightConcurrent.Load(),
		float64(serialDur)/float64(concurrentDur))
}

func BenchmarkSubscriber_SSEDrainUnderSlowSyncer(b *testing.B) {
	const burstCount = 256
	const simulatedRestLatency = 50 * time.Millisecond

	for range b.N {
		b.StopTimer()
		hub := NewEventHub(DefaultEventBufferSize)
		_, rp, svc, resyncFrames := newTestOriginSSEHarness(b, hub)

		sub := NewSubscriber(rp, svc, nil)
		sub.mu.Lock()
		sub.lastEpoch = hub.Epoch()
		sub.lastSeq = 0
		sub.needSync = false
		sub.mu.Unlock()

		sub.eventHandler = func(ctx context.Context, _ *bot.Client, _ WireEvent) {
			timer := time.NewTimer(simulatedRestLatency)
			defer timer.Stop()
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() {
			done <- sub.connectOnce(ctx, nil)
		}()

		for {
			hub.mu.RLock()
			n := len(hub.subs)
			hub.mu.RUnlock()
			if n > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		boardID := uuid.New()
		threadID := uuid.New()

		b.StartTimer()
		for i := range burstCount {
			hub.Publish(bbs.Event{
				Type:     bbs.EventPostCreated,
				BoardID:  boardID,
				ThreadID: threadID,
				PostID:   uuid.New(),
				Post:     &bbs.Post{ResNumber: uint32(i + 1)},
			})
			time.Sleep(250 * time.Microsecond)
		}

		// Wait for SSE reader to drain all 256 frames from EventHub without overflow.
		for {
			hub.mu.RLock()
			subCount := len(hub.subs)
			maxQueued := 0
			for _, hs := range hub.subs {
				if len(hs.ch) > maxQueued {
					maxQueued = len(hs.ch)
				}
			}
			hub.mu.RUnlock()
			if subCount == 0 || resyncFrames.Load() > 0 {
				cancel()
				<-done
				b.Fatalf("EventHub overflow disconnect detected (subCount=%d, resyncFrames=%d)", subCount, resyncFrames.Load())
			}
			if maxQueued == 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		b.StopTimer()

		cancel()
		<-done
	}
}

func BenchmarkSubscriber_ResyncMountedBoards(b *testing.B) {
	const (
		boardsCount      = 3
		mountsPerBoard   = 2
		mirroredPerBoard = 4
		unmirroredPerBrd = 2
		httpLatency      = 5 * time.Millisecond
	)

	b.Run("serial_concurrency_1", func(b *testing.B) {
		sub, _, _, _ := setupResyncBenchmarkEnv(b, boardsCount, mountsPerBoard, mirroredPerBoard, unmirroredPerBrd, httpLatency)
		sub.resyncConcurrency = 1
		b.ResetTimer()
		for b.Loop() {
			if err := sub.resyncMountedBoards(context.Background(), nil, nil); err != nil {
				b.Fatalf("resyncMountedBoards failed: %v", err)
			}
		}
	})

	b.Run("concurrent_4", func(b *testing.B) {
		sub, _, _, _ := setupResyncBenchmarkEnv(b, boardsCount, mountsPerBoard, mirroredPerBoard, unmirroredPerBrd, httpLatency)
		sub.resyncConcurrency = defaultResyncConcurrency
		b.ResetTimer()
		for b.Loop() {
			if err := sub.resyncMountedBoards(context.Background(), nil, nil); err != nil {
				b.Fatalf("resyncMountedBoards failed: %v", err)
			}
		}
	})
}
