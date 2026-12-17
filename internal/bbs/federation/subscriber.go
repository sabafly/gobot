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
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/discordsync"
	"github.com/sabafly/gobot/internal/i18n"
)

const (
	minReconnectBackoff      = 1 * time.Second
	maxReconnectBackoff      = 60 * time.Second
	maxSSETokenBytes         = 4 * 1024 * 1024
	defaultEventQueueSize    = 512
	defaultResyncConcurrency = 4
)

// Subscriber maintains a persistent SSE event stream against Origin and drives idempotent catch-up
// and live updates into the Listener's discordsync.Syncer.
type Subscriber struct {
	provider *RemoteProvider
	svc      *bbs.Service
	syncer   *discordsync.Syncer

	eventQueueSize    int
	resyncConcurrency int
	eventHandler      func(ctx context.Context, client *bot.Client, we WireEvent)

	mu        sync.Mutex
	lastSeq   uint64
	lastEpoch string
	needSync  bool
}

// NewSubscriber constructs a federation SSE subscriber for provider.
func NewSubscriber(provider *RemoteProvider, svc *bbs.Service, syncer *discordsync.Syncer) *Subscriber {
	return &Subscriber{
		provider: provider,
		svc:      svc,
		syncer:   syncer,
		needSync: true,
	}
}

func jitterDuration(base time.Duration) time.Duration {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return base
	}
	v := binary.LittleEndian.Uint32(b[:])
	// Add up to +25% jitter
	jitter := time.Duration(v % uint32(max(base/4, time.Millisecond)))
	return base + jitter
}

// Run loops until ctx is cancelled, streaming Origin SSE events and catching up on reconnects.
func (sub *Subscriber) Run(ctx context.Context, client *bot.Client) {
	backoff := minReconnectBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		connectedCleanly := sub.connectOnce(ctx, client)
		if ctx.Err() != nil {
			return
		}
		if connectedCleanly {
			backoff = minReconnectBackoff
		}
		wait := jitterDuration(backoff)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, maxReconnectBackoff)
	}
}

func (sub *Subscriber) connectOnce(ctx context.Context, client *bot.Client) bool {
	caps, err := sub.provider.Client().GetCapabilities(ctx)
	if err != nil {
		slog.Warn("bbs federation failed to fetch origin capabilities", "remote", sub.provider.RemoteKey(), "err", err)
		return false
	}
	prevCaps := sub.provider.Capabilities()
	sub.provider.UpdateCapabilities(*caps)
	nextCaps := sub.provider.Capabilities()
	capsChanged := prevCaps.CanCreateThread != nextCaps.CanCreateThread || prevCaps.CanCreatePost != nextCaps.CanCreatePost

	sub.mu.Lock()
	afterSeq := sub.lastSeq
	epoch := sub.lastEpoch
	needResync := sub.needSync || epoch == "" || epoch != caps.InstanceEpoch
	if needResync {
		afterSeq = caps.LatestSeq
		epoch = caps.InstanceEpoch
	}
	sub.mu.Unlock()

	if needResync {
		// Perform catch-up BEFORE opening the SSE stream so slow HTTP resyncs cannot
		// overflow the Origin subscriber buffer and trigger a reconnect/resync loop.
		if err := sub.resyncMountedBoards(ctx, client, caps.AllowedBoardIDs); err != nil {
			if ctx.Err() == nil {
				slog.Warn("bbs federation resync failed; retaining cursor for retry",
					"remote", sub.provider.RemoteKey(), "err", err)
			}
			return false
		}
		if ctx.Err() != nil {
			return false
		}
		sub.mu.Lock()
		sub.lastEpoch = caps.InstanceEpoch
		sub.lastSeq = caps.LatestSeq
		sub.needSync = false
		sub.mu.Unlock()
	} else if capsChanged {
		sub.refreshMountedGuides(ctx, client)
	}

	resp, err := sub.provider.Client().OpenEventsStream(ctx, afterSeq, epoch)
	if err != nil {
		slog.Warn("bbs federation SSE connect failed", "remote", sub.provider.RemoteKey(), "err", err)
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	queueCap := sub.eventQueueSize
	if queueCap <= 0 {
		queueCap = defaultEventQueueSize
	}

	workerCtx, cancelWorker := context.WithCancel(ctx)
	eventCh := make(chan WireEvent, queueCap)
	var workerWG sync.WaitGroup
	// Safety net ensuring the worker always exits before connectOnce returns.
	defer func() {
		cancelWorker()
		workerWG.Wait()
	}()

	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		for {
			select {
			case <-workerCtx.Done():
				return
			case we, ok := <-eventCh:
				if !ok {
					return
				}
				if workerCtx.Err() != nil {
					return
				}
				sub.dispatchWireEvent(workerCtx, client, we)
				if workerCtx.Err() != nil {
					return
				}
				sub.mu.Lock()
				if we.Epoch != "" {
					sub.lastEpoch = we.Epoch
				}
				if we.Seq > sub.lastSeq {
					sub.lastSeq = we.Seq
				}
				sub.mu.Unlock()
			}
		}
	}()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSETokenBytes)

	var evName, evID, evData strings.Builder
	resyncRequested := false
	dispatchFrame := func() bool {
		if evData.Len() == 0 && evName.Len() == 0 && evID.Len() == 0 {
			return true
		}
		name := strings.TrimSpace(evName.String())
		idStr := strings.TrimSpace(evID.String())
		dataStr := strings.TrimSpace(evData.String())
		evName.Reset()
		evID.Reset()
		evData.Reset()

		if dataStr == "" {
			return true
		}

		switch name {
		case "resync":
			// Close the current stream, cancel pending worker work, and let the next connectOnce
			// run resyncMountedBoards before subscribing to avoid overflowing the SSE buffer.
			resyncRequested = true
			cancelWorker()
			sub.mu.Lock()
			sub.needSync = true
			sub.mu.Unlock()
			return false
		case "ready":
			var meta struct {
				Epoch     string `json:"epoch"`
				LatestSeq uint64 `json:"latest_seq"`
			}
			if uErr := json.Unmarshal([]byte(dataStr), &meta); uErr == nil {
				sub.mu.Lock()
				if meta.Epoch != "" {
					sub.lastEpoch = meta.Epoch
				}
				if meta.LatestSeq > sub.lastSeq && sub.lastSeq == 0 {
					sub.lastSeq = meta.LatestSeq
				}
				sub.mu.Unlock()
			}
			return true
		}

		var we WireEvent
		if uErr := json.Unmarshal([]byte(dataStr), &we); uErr != nil {
			slog.Warn("bbs federation SSE invalid payload", "remote", sub.provider.RemoteKey(), "event", name, "err", uErr)
			return true
		}
		if idStr != "" {
			if parsedID, pErr := strconv.ParseUint(idStr, 10, 64); pErr == nil && we.Seq == 0 {
				we.Seq = parsedID
			}
		}

		select {
		case eventCh <- we:
			return true
		default:
			slog.Warn("bbs federation SSE worker queue full; closing stream for resync",
				"remote", sub.provider.RemoteKey(), "queue_cap", queueCap, "seq", we.Seq)
			resyncRequested = true
			cancelWorker()
			sub.mu.Lock()
			sub.needSync = true
			sub.mu.Unlock()
			return false
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if !dispatchFrame() {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, hasColon := strings.Cut(line, ":")
		if hasColon {
			val = strings.TrimPrefix(val, " ")
		} else {
			field = line
			val = ""
		}
		switch field {
		case "event":
			evName.Reset()
			evName.WriteString(val)
		case "id":
			evID.Reset()
			evID.WriteString(val)
		case "data":
			if evData.Len() > 0 {
				evData.WriteByte('\n')
			}
			evData.WriteString(val)
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil && !resyncRequested {
		slog.Warn("bbs federation SSE stream ended with error", "remote", sub.provider.RemoteKey(), "err", err)
	}
	_ = resp.Body.Close()
	if resyncRequested {
		cancelWorker()
	}
	close(eventCh)
	workerWG.Wait()
	cancelWorker()
	return !resyncRequested
}

func (sub *Subscriber) dispatchWireEvent(ctx context.Context, client *bot.Client, we WireEvent) {
	if sub.eventHandler != nil {
		sub.eventHandler(ctx, client, we)
		return
	}
	sub.handleWireEvent(ctx, client, we)
}

func (sub *Subscriber) hasActiveMountsForBoard(ctx context.Context, boardID uuid.UUID) bool {
	if boardID == uuid.Nil || sub.svc == nil || sub.svc.Store == nil {
		return false
	}
	mounts, err := sub.svc.Store.ListActiveBoardMountsByBoard(ctx, boardID)
	return err == nil && len(mounts) > 0
}

func (sub *Subscriber) handleWireEvent(ctx context.Context, client *bot.Client, we WireEvent) {
	if we.Board != nil {
		b := sub.provider.rewriteBoard(*we.Board)
		we.Board = &b
	}
	if we.Thread != nil {
		t := sub.provider.rewriteThread(*we.Thread)
		we.Thread = &t
	}

	switch we.Type {
	case bbs.EventBoardUpdated:
		sub.provider.InvalidateMetadataCache()
		if sub.syncer != nil && client != nil {
			sub.refreshBoardMountsGuides(ctx, client, we.BoardID)
		}
	case bbs.EventBoardDeleted:
		sub.provider.InvalidateMetadataCache()
		if mounts, err := sub.svc.Store.ListActiveBoardMountsByBoard(ctx, we.BoardID); err == nil {
			for _, m := range mounts {
				_ = sub.svc.Store.DeactivateBoardMount(ctx, m.ID)
			}
		}
	case bbs.EventThreadCreated:
		if sub.syncer == nil || client == nil || we.Board == nil || we.Thread == nil || we.Post == nil {
			return
		}
		if !sub.hasActiveMountsForBoard(ctx, we.BoardID) {
			return
		}
		sub.syncer.FanoutThread(ctx, client, *we.Board, *we.Thread, *we.Post, i18n.DefaultLocale())
	case bbs.EventPostCreated:
		if sub.syncer == nil || client == nil || we.Board == nil || we.Thread == nil || we.Post == nil {
			return
		}
		if !sub.hasActiveMountsForBoard(ctx, we.BoardID) {
			return
		}
		sub.syncer.FanoutPost(ctx, client, *we.Board, *we.Thread, *we.Post, we.BackwardRefs, i18n.DefaultLocale())
	case bbs.EventPostAboned:
		if sub.syncer == nil || client == nil || we.Thread == nil || we.Post == nil {
			return
		}
		if err := sub.syncer.SyncAbone(ctx, client, *we.Post, *we.Thread); err != nil {
			slog.Warn("bbs federation sync abone failed", "post_id", we.Post.ID, "err", err)
		}
	case bbs.EventThreadArchived:
		if sub.syncer == nil || client == nil || we.Board == nil || we.Thread == nil {
			return
		}
		sub.syncer.SyncArchive(ctx, client, *we.Board, *we.Thread, we.HitMaxRes)
	}
}

func (sub *Subscriber) refreshMountedGuides(ctx context.Context, client *bot.Client) {
	if sub.syncer == nil || client == nil || sub.svc == nil {
		return
	}
	active := true
	mounts, err := sub.svc.Store.ListBoardMounts(ctx, bbs.BoardMountFilter{Active: &active})
	if err != nil {
		return
	}
	for _, m := range mounts {
		if m.ProviderKey != sub.provider.Key() {
			continue
		}
		sub.syncer.RefreshBoardGuide(ctx, client, m.GuildID, m.BoardID, discord.Locale(m.Locale))
	}
}

func (sub *Subscriber) refreshBoardMountsGuides(ctx context.Context, client *bot.Client, boardID uuid.UUID) {
	mounts, err := sub.svc.Store.ListActiveBoardMountsByBoard(ctx, boardID)
	if err != nil {
		return
	}
	for _, m := range mounts {
		sub.syncer.RefreshBoardGuide(ctx, client, m.GuildID, m.BoardID, discord.Locale(m.Locale))
	}
}

func runBoundedPool(ctx context.Context, concurrency int, total int, fn func(idx int)) {
	if total <= 0 {
		return
	}
	if concurrency <= 0 {
		concurrency = defaultResyncConcurrency
	}
	workers := min(concurrency, total)
	if workers <= 1 {
		for i := range total {
			if ctx.Err() != nil {
				return
			}
			fn(i)
		}
		return
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					continue
				}
				fn(idx)
			}
		}()
	}

	for i := range total {
		if ctx.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

func isPermanentNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, bbs.ErrNotFound) {
		return true
	}
	if apiErr, ok := asAPIError(err); ok {
		return apiErr.StatusCode == http.StatusNotFound || apiErr.Code == CodeNotFound
	}
	return false
}

func (sub *Subscriber) resyncMountedBoards(ctx context.Context, client *bot.Client, allowedBoardIDs []uuid.UUID) error {
	if sub.svc == nil || sub.svc.Store == nil {
		return nil
	}
	sub.provider.InvalidateMetadataCache()
	active := true
	mounts, err := sub.svc.Store.ListBoardMounts(ctx, bbs.BoardMountFilter{Active: &active})
	if err != nil {
		slog.Warn("bbs federation resync failed to list mounts", "remote", sub.provider.RemoteKey(), "err", err)
		return fmt.Errorf("list board mounts: %w", err)
	}

	type boardGroup struct {
		boardID uuid.UUID
		mounts  []bbs.BoardMount

		board         *bbs.Board
		boardErr      error
		activeThreads []bbs.Thread
		threadsErr    error
	}

	groupIndex := make(map[uuid.UUID]int)
	groups := make([]*boardGroup, 0)
	for _, m := range mounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if m.ProviderKey != sub.provider.Key() {
			continue
		}
		if len(allowedBoardIDs) > 0 && !slices.Contains(allowedBoardIDs, m.BoardID) {
			slog.Warn("bbs federation board currently excluded by origin allowed_board_ids; preserving mount",
				"remote", sub.provider.RemoteKey(), "board_id", m.BoardID, "mount_id", m.ID)
			continue
		}
		idx, ok := groupIndex[m.BoardID]
		if !ok {
			idx = len(groups)
			groupIndex[m.BoardID] = idx
			groups = append(groups, &boardGroup{boardID: m.BoardID})
		}
		groups[idx].mounts = append(groups[idx].mounts, m)
	}
	if len(groups) == 0 {
		return nil
	}

	concurrency := sub.resyncConcurrency
	if concurrency <= 0 {
		concurrency = defaultResyncConcurrency
	}

	// Phase 1: Deduplicated GetBoard and active ListThreads per unique BoardID with bounded concurrency.
	runBoundedPool(ctx, concurrency, len(groups), func(i int) {
		g := groups[i]
		board, bErr := sub.provider.GetBoard(ctx, g.boardID)
		g.board = board
		g.boardErr = bErr
		if bErr != nil || ctx.Err() != nil {
			return
		}
		activeStatus := bbs.ThreadStatusActive
		threads, ltErr := sub.provider.ListThreads(ctx, bbs.ThreadFilter{
			BoardID: g.boardID,
			Status:  &activeStatus,
			Limit:   50,
		})
		g.activeThreads = threads
		g.threadsErr = ltErr
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Prepare mount guide refreshes and deduplicated per-thread resync tasks on the main goroutine
	// so local store reads/deactivations remain sequential and each ThreadID is processed by at most
	// one worker (preserving strict per-thread sequential post fanout).
	type threadResyncTask struct {
		board          bbs.Board
		threadID       uuid.UUID
		locale         discord.Locale
		hasMirror      bool
		minSyncedRes   uint32
		maxSyncedRes   uint32
		needsArchive   bool
		needsNewThread bool
		activeThread   bbs.Thread
	}

	var (
		resyncErrs  []error
		guideMounts []bbs.BoardMount
	)
	tasks := make([]*threadResyncTask, 0)
	taskByThread := make(map[uuid.UUID]*threadResyncTask)

	deactivateBoardMounts := func(boardID uuid.UUID, boardMounts []bbs.BoardMount) {
		for _, m := range boardMounts {
			if dErr := sub.svc.Store.DeactivateBoardMount(ctx, m.ID); dErr != nil {
				slog.Warn("bbs federation resync failed to deactivate deleted board mount",
					"remote", sub.provider.RemoteKey(), "board_id", boardID, "mount_id", m.ID, "err", dErr)
				resyncErrs = append(resyncErrs, fmt.Errorf("deactivate board mount %s: %w", m.ID, dErr))
			}
		}
	}

	for _, g := range groups {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if g.boardErr != nil {
			if isPermanentNotFound(g.boardErr) {
				deactivateBoardMounts(g.boardID, g.mounts)
			} else {
				slog.Warn("bbs federation resync board lookup failed",
					"remote", sub.provider.RemoteKey(), "board_id", g.boardID, "err", g.boardErr)
				resyncErrs = append(resyncErrs, fmt.Errorf("get board %s: %w", g.boardID, g.boardErr))
			}
			continue
		}
		if g.board == nil {
			continue
		}
		if g.threadsErr != nil {
			if isPermanentNotFound(g.threadsErr) {
				slog.Warn("bbs federation resync board not found while listing threads; deactivating mounts",
					"remote", sub.provider.RemoteKey(), "board_id", g.boardID, "err", g.threadsErr)
				deactivateBoardMounts(g.boardID, g.mounts)
				continue
			}
			slog.Warn("bbs federation resync active threads failed",
				"remote", sub.provider.RemoteKey(), "board_id", g.boardID, "err", g.threadsErr)
			resyncErrs = append(resyncErrs, fmt.Errorf("list active threads for board %s: %w", g.boardID, g.threadsErr))
		}

		for _, m := range g.mounts {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if sub.syncer != nil && client != nil {
				guideMounts = append(guideMounts, m)
			}

			mirrors, tmErr := sub.svc.Store.ListThreadMirrorsByMount(ctx, m.ID)
			if tmErr != nil {
				slog.Warn("bbs federation resync failed to list thread mirrors",
					"remote", sub.provider.RemoteKey(), "mount_id", m.ID, "err", tmErr)
				resyncErrs = append(resyncErrs, fmt.Errorf("list thread mirrors for mount %s: %w", m.ID, tmErr))
				continue
			}
			mirroredThreadIDs := make(map[uuid.UUID]struct{}, len(mirrors))
			for _, mirror := range mirrors {
				mirroredThreadIDs[mirror.ThreadID] = struct{}{}
				task, exists := taskByThread[mirror.ThreadID]
				if !exists {
					task = &threadResyncTask{
						board:        *g.board,
						threadID:     mirror.ThreadID,
						locale:       discord.Locale(m.Locale),
						hasMirror:    true,
						minSyncedRes: mirror.SyncedUpToRes,
						maxSyncedRes: mirror.SyncedUpToRes,
						needsArchive: !mirror.ArchivedSynced,
					}
					taskByThread[mirror.ThreadID] = task
					tasks = append(tasks, task)
				} else {
					if !task.hasMirror || mirror.SyncedUpToRes < task.minSyncedRes {
						task.minSyncedRes = mirror.SyncedUpToRes
					}
					if !task.hasMirror || mirror.SyncedUpToRes > task.maxSyncedRes {
						task.maxSyncedRes = mirror.SyncedUpToRes
					}
					task.hasMirror = true
					if !mirror.ArchivedSynced {
						task.needsArchive = true
					}
				}
			}

			if g.threadsErr != nil {
				continue
			}
			for _, th := range g.activeThreads {
				if _, ok := mirroredThreadIDs[th.ID]; ok {
					continue
				}
				if th.CreatedAt.Before(m.CreatedAt) {
					continue
				}
				task, exists := taskByThread[th.ID]
				if !exists {
					task = &threadResyncTask{
						board:          *g.board,
						threadID:       th.ID,
						locale:         discord.Locale(m.Locale),
						needsNewThread: true,
						activeThread:   th,
					}
					taskByThread[th.ID] = task
					tasks = append(tasks, task)
				} else {
					task.needsNewThread = true
					task.activeThread = th
				}
			}
		}
	}

	// Phase 2: Execute board guide refreshes and per-thread resync tasks with bounded concurrency.
	if len(guideMounts) > 0 {
		runBoundedPool(ctx, concurrency, len(guideMounts), func(i int) {
			m := guideMounts[i]
			sub.syncer.RefreshBoardGuide(ctx, client, m.GuildID, m.BoardID, discord.Locale(m.Locale))
		})
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	var taskErrMu sync.Mutex
	appendTaskErr := func(err error) {
		taskErrMu.Lock()
		resyncErrs = append(resyncErrs, err)
		taskErrMu.Unlock()
	}

	runBoundedPool(ctx, concurrency, len(tasks), func(i int) {
		task := tasks[i]
		if ctx.Err() != nil {
			return
		}
		if task.needsNewThread {
			posts, pErr := sub.provider.Client().ListPostsAfterRes(ctx, task.threadID, 0)
			if pErr != nil {
				if isPermanentNotFound(pErr) {
					slog.Warn("bbs federation resync new thread not found; skipping",
						"remote", sub.provider.RemoteKey(), "thread_id", task.threadID, "err", pErr)
					return
				}
				slog.Warn("bbs federation resync new thread posts failed",
					"remote", sub.provider.RemoteKey(), "thread_id", task.threadID, "err", pErr)
				appendTaskErr(fmt.Errorf("list posts for new thread %s: %w", task.threadID, pErr))
				return
			}
			if len(posts) == 0 {
				return
			}
			if sub.syncer != nil && client != nil {
				sub.syncer.FanoutThread(ctx, client, task.board, task.activeThread, posts[0], task.locale)
				for _, post := range posts[1:] {
					if ctx.Err() != nil {
						return
					}
					sub.syncer.FanoutPost(ctx, client, task.board, task.activeThread, post, nil, task.locale)
				}
				if task.hasMirror && task.maxSyncedRes > 0 {
					for _, post := range posts {
						if ctx.Err() != nil {
							return
						}
						if post.Abone && post.ResNumber <= task.maxSyncedRes {
							sub.reconcileAbonedPost(ctx, client, post, task.activeThread)
						}
					}
				}
			}
			return
		}

		thread, tErr := sub.provider.GetThread(ctx, task.threadID)
		if tErr != nil {
			if isPermanentNotFound(tErr) {
				slog.Warn("bbs federation resync mirrored thread not found; skipping",
					"remote", sub.provider.RemoteKey(), "thread_id", task.threadID, "err", tErr)
				return
			}
			slog.Warn("bbs federation resync thread lookup failed",
				"remote", sub.provider.RemoteKey(), "thread_id", task.threadID, "err", tErr)
			appendTaskErr(fmt.Errorf("get thread %s: %w", task.threadID, tErr))
			return
		}
		posts, pErr := sub.provider.Client().ListPostsAfterRes(ctx, task.threadID, task.minSyncedRes)
		if pErr != nil {
			if isPermanentNotFound(pErr) {
				slog.Warn("bbs federation resync mirrored thread posts not found; skipping",
					"remote", sub.provider.RemoteKey(), "thread_id", task.threadID, "err", pErr)
				return
			}
			slog.Warn("bbs federation resync posts failed",
				"remote", sub.provider.RemoteKey(), "thread_id", task.threadID, "err", pErr)
			appendTaskErr(fmt.Errorf("list posts for thread %s: %w", task.threadID, pErr))
			return
		}
		if sub.syncer != nil && client != nil {
			for _, post := range posts {
				if ctx.Err() != nil {
					return
				}
				sub.syncer.FanoutPost(ctx, client, task.board, *thread, post, nil, task.locale)
			}
			if thread.Status == bbs.ThreadStatusArchived && task.needsArchive {
				sub.syncer.SyncArchive(ctx, client, task.board, *thread, thread.ResCount >= thread.Rules.Normalize().MaxRes)
			}
			if task.maxSyncedRes > 0 {
				if err := sub.reconcileThreadAbones(ctx, client, *thread, task.maxSyncedRes); err != nil {
					appendTaskErr(err)
				}
			}
		}
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.Join(resyncErrs...)
}

func (sub *Subscriber) reconcileThreadAbones(ctx context.Context, client *bot.Client, thread bbs.Thread, upToRes uint32) error {
	if sub.syncer == nil || client == nil || upToRes == 0 {
		return nil
	}
	abonedPosts, err := sub.provider.Client().ListAbonedPostsUpToRes(ctx, thread.ID, upToRes)
	if err != nil {
		if isPermanentNotFound(err) {
			slog.Warn("bbs federation resync aboned posts thread not found; skipping",
				"remote", sub.provider.RemoteKey(), "thread_id", thread.ID, "err", err)
			return nil
		}
		slog.Warn("bbs federation resync aboned posts failed",
			"remote", sub.provider.RemoteKey(), "thread_id", thread.ID, "err", err)
		return fmt.Errorf("list aboned posts for thread %s: %w", thread.ID, err)
	}
	for _, post := range abonedPosts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !post.Abone || post.ResNumber > upToRes {
			continue
		}
		sub.reconcileAbonedPost(ctx, client, post, thread)
	}
	return nil
}

func (sub *Subscriber) reconcileAbonedPost(ctx context.Context, client *bot.Client, post bbs.Post, thread bbs.Thread) {
	if sub.syncer == nil || client == nil || sub.svc == nil || sub.svc.Store == nil {
		return
	}
	mirrors, err := sub.svc.Store.ListPostMirrorsByPost(ctx, post.ID)
	if err != nil {
		slog.Warn("bbs federation resync list post mirrors failed", "post_id", post.ID, "err", err)
		return
	}
	needsSync := false
	for _, pm := range mirrors {
		if !pm.AboneSynced {
			needsSync = true
			break
		}
	}
	if !needsSync {
		return
	}
	if err := sub.syncer.SyncAbone(ctx, client, post, thread); err != nil {
		slog.Warn("bbs federation resync sync abone failed", "post_id", post.ID, "err", err)
	}
}
