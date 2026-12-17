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
	"container/heap"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/uuidv7"
)

const (
	MaxForwardAnchorEditsPerPost = 5
	MaxFanoutConcurrency         = 4
	defaultLocaleRefreshDebounce = 500 * time.Millisecond
	defaultLocaleRefreshTimeout  = 30 * time.Second
)

// ErrSourceMountInactive indicates the originating mount was deactivated or missing during publish.
var ErrSourceMountInactive = errors.New("discordsync: source board mount is inactive")

type anchorItem struct {
	client  *bot.Client
	guildID snowflake.ID
	thread  bbs.Thread
	resNums []uint32
	locale  discord.Locale
}

type anchorQueue struct {
	running bool
	jobs    []anchorItem
}

type guildLocaleRefreshState struct {
	parentCtx context.Context
	client    *bot.Client
	fallback  discord.Locale
	dirty     bool
	running   bool
	gen       uint64
	timer     *time.Timer
}

type mountThreadKey struct {
	mountID  uuid.UUID
	threadID uuid.UUID
}

type postSyncWaiter struct {
	resNumber uint32
	seq       uint64
	ready     chan struct{}
	index     int
	granted   bool
}

type postSyncWaiterHeap []*postSyncWaiter

func (h postSyncWaiterHeap) Len() int { return len(h) }

func (h postSyncWaiterHeap) Less(i, j int) bool {
	if h[i].resNumber != h[j].resNumber {
		return h[i].resNumber < h[j].resNumber
	}
	return h[i].seq < h[j].seq
}

func (h postSyncWaiterHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *postSyncWaiterHeap) Push(x any) {
	w := x.(*postSyncWaiter)
	w.index = len(*h)
	*h = append(*h, w)
}

func (h *postSyncWaiterHeap) Pop() any {
	old := *h
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.index = -1
	*h = old[:n-1]
	return w
}

type postSyncQueue struct {
	running bool
	waiters postSyncWaiterHeap
}

// Syncer bridges BBS domain state with Discord channels, threads, and multi-guild mirrors.
type Syncer struct {
	Service               *bbs.Service
	Validator             PayloadValidator
	Debouncer             *ControlPanelDebouncer
	DMCache               *DMChannelCache
	Guard                 *InvalidRequestGuard
	CanSendDM             func(ctx context.Context, userID snowflake.ID) bool
	UserLocale            func(ctx context.Context, userID snowflake.ID) discord.Locale
	GuildLocale           func(ctx context.Context, guildID snowflake.ID) discord.Locale
	LocaleRefreshDebounce time.Duration
	LocaleRefreshTimeout  time.Duration

	anchorMu          sync.Mutex
	anchorQ           map[snowflake.ID]*anchorQueue
	localeRefreshMu   sync.Mutex
	localeRefresh     map[snowflake.ID]*guildLocaleRefreshState
	postSyncMu        sync.Mutex
	postSyncSeq       uint64
	postSyncQ         map[mountThreadKey]*postSyncQueue
	threadEditLocks   bbs.KeyedMutex[snowflake.ID]
	channelGuideLocks bbs.KeyedMutex[snowflake.ID]
	mountThreadLocks  bbs.KeyedMutex[mountThreadKey]
}

func (s *Syncer) boardGuideOptions(board bbs.Board) BoardGuideOptions {
	var opts BoardGuideOptions
	if s != nil && s.Service != nil && s.Service.Registry != nil {
		if p, err := s.Service.Registry.Get(board.ProviderKey); err == nil && p != nil {
			if fp, ok := p.(bbs.FederatedProvider); ok {
				opts.ProviderLabel = fp.DisplayLabel()
			}
			opts.ReadOnly = !p.Capabilities().CanCreateThread
		}
	}
	return opts
}

func (s *Syncer) threadControlPanelOptions(board bbs.Board) ThreadControlPanelOptions {
	opts := ThreadControlPanelOptions{CanPost: true, CanReport: true}
	if s != nil && s.Service != nil && s.Service.Registry != nil {
		if p, err := s.Service.Registry.Get(board.ProviderKey); err == nil && p != nil {
			caps := p.Capabilities()
			opts.CanPost = caps.CanCreatePost
			if fp, ok := p.(bbs.FederatedProvider); ok {
				opts.CanReport = fp.CanReport()
			}
		}
	}
	return opts
}

// ResolveGuildLocale returns the guild's preferred Discord locale from cache, falling back cleanly.
func ResolveGuildLocale(client *bot.Client, guildID snowflake.ID, fallback discord.Locale) discord.Locale {
	if client != nil && guildID != 0 {
		if g, ok := client.Caches.Guild(guildID); ok && g.PreferredLocale != "" {
			return discord.Locale(g.PreferredLocale)
		}
	}
	if fallback != "" && fallback != discord.LocaleUnknown {
		return fallback
	}
	return i18n.DefaultLocale()
}

// ResolveMountLocale returns the effective locale for a board mount.
func ResolveMountLocale(client *bot.Client, mount bbs.BoardMount) discord.Locale {
	var fb discord.Locale
	if mount.Locale != "" {
		fb = discord.Locale(mount.Locale)
	}
	return ResolveGuildLocale(client, mount.GuildID, fb)
}

// ResolveGuildLocale resolves the guild's effective locale, preferring any explicit override
// configured via Syncer.GuildLocale before falling back to Discord's PreferredLocale or fallback.
func (s *Syncer) ResolveGuildLocale(ctx context.Context, client *bot.Client, guildID snowflake.ID, fallback discord.Locale) discord.Locale {
	if s != nil && s.GuildLocale != nil && guildID != 0 {
		if ov := s.GuildLocale(ctx, guildID); ov != "" && ov != discord.LocaleUnknown {
			return ov
		}
	}
	return ResolveGuildLocale(client, guildID, fallback)
}

// ResolveMountLocale returns the effective locale for mount, respecting Syncer.GuildLocale.
func (s *Syncer) ResolveMountLocale(ctx context.Context, client *bot.Client, mount bbs.BoardMount) discord.Locale {
	return s.resolveMountLocaleWithFallback(ctx, client, mount, "")
}

func (s *Syncer) resolveMountLocaleWithFallback(ctx context.Context, client *bot.Client, mount bbs.BoardMount, fallback discord.Locale) discord.Locale {
	var fb discord.Locale
	if fallback != "" && fallback != discord.LocaleUnknown {
		fb = fallback
	} else if mount.Locale != "" {
		fb = discord.Locale(mount.Locale)
	}
	return s.ResolveGuildLocale(ctx, client, mount.GuildID, fb)
}

// ScheduleRefreshGuildBoardGuides coalesces rapid guild locale updates per guildID and executes
// RefreshGuildBoardGuides under a bounded timeout derived from parentCtx (single-flight per guild).
func (s *Syncer) ScheduleRefreshGuildBoardGuides(parentCtx context.Context, client *bot.Client, guildID snowflake.ID, fallbackLocale discord.Locale) {
	if s == nil || client == nil || guildID == 0 {
		return
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return
	}

	debounce := s.LocaleRefreshDebounce
	if debounce <= 0 {
		debounce = defaultLocaleRefreshDebounce
	}

	s.localeRefreshMu.Lock()
	defer s.localeRefreshMu.Unlock()
	if s.localeRefresh == nil {
		s.localeRefresh = make(map[snowflake.ID]*guildLocaleRefreshState)
	}
	st, ok := s.localeRefresh[guildID]
	if !ok {
		st = &guildLocaleRefreshState{}
		s.localeRefresh[guildID] = st
	}
	st.parentCtx = parentCtx
	st.client = client
	st.fallback = fallbackLocale
	st.dirty = true
	if st.running {
		return
	}
	st.gen++
	gen := st.gen
	if st.timer != nil {
		st.timer.Stop()
	}
	st.timer = time.AfterFunc(debounce, func() {
		s.runScheduledGuildLocaleRefresh(guildID, gen)
	})
}

func (s *Syncer) runScheduledGuildLocaleRefresh(guildID snowflake.ID, gen uint64) {
	s.localeRefreshMu.Lock()
	st := s.localeRefresh[guildID]
	if st == nil || st.gen != gen || st.running || !st.dirty {
		s.localeRefreshMu.Unlock()
		return
	}
	st.running = true
	st.timer = nil

	timeout := s.LocaleRefreshTimeout
	if timeout <= 0 {
		timeout = defaultLocaleRefreshTimeout
	}

	for st.dirty {
		parentCtx := st.parentCtx
		client := st.client
		fallback := st.fallback
		st.dirty = false
		if parentCtx == nil || parentCtx.Err() != nil || client == nil {
			break
		}
		s.localeRefreshMu.Unlock()

		runCtx, cancel := context.WithTimeout(parentCtx, timeout)
		s.RefreshGuildBoardGuides(runCtx, client, guildID, fallback)
		cancel()

		s.localeRefreshMu.Lock()
	}
	st.running = false
	if s.localeRefresh[guildID] == st && !st.dirty && st.timer == nil {
		delete(s.localeRefresh, guildID)
	}
	s.localeRefreshMu.Unlock()
}

// RefreshGuildBoardGuides re-renders active board guides in guildID using the updated effective locale.
func (s *Syncer) RefreshGuildBoardGuides(ctx context.Context, client *bot.Client, guildID snowflake.ID, fallbackLocale discord.Locale) {
	if s == nil || s.Service == nil || client == nil || guildID == 0 {
		return
	}
	mounts, err := s.Service.Store.ListBoardMountsByGuild(ctx, guildID)
	if err != nil {
		slog.Warn("bbs failed to list guild mounts for locale refresh", "guild_id", guildID, "err", err)
		return
	}
	activeMounts := make([]bbs.BoardMount, 0, len(mounts))
	for _, m := range mounts {
		if m.Active {
			activeMounts = append(activeMounts, m)
		}
	}
	if len(activeMounts) == 0 {
		return
	}
	boardsByID, err := s.Service.GetBoardsByMounts(ctx, activeMounts)
	if err != nil {
		slog.Warn("bbs failed to resolve boards for locale refresh", "guild_id", guildID, "err", err)
		return
	}
	for _, m := range activeMounts {
		b, ok := boardsByID[m.BoardID]
		if !ok {
			continue
		}
		cp := b
		s.refreshBoardGuide(ctx, client, guildID, m.BoardID, fallbackLocale, &cp)
	}
}

// ResolveUserLocaleFromDB looks up the user's saved locale in gobot's core users table.
func ResolveUserLocaleFromDB(ctx context.Context, gdb *database.DB, userID snowflake.ID) discord.Locale {
	if gdb == nil || gdb.DB == nil {
		return discord.LocaleJapanese
	}
	u, err := database.GetOrCreateUser(gdb.DB.WithContext(ctx), userID)
	if err != nil || u.Locale == "" || u.Locale == discord.LocaleUnknown {
		return discord.LocaleJapanese
	}
	return u.Locale
}

// NewSyncer initializes a Syncer with default safety guards.
func NewSyncer(svc *bbs.Service) *Syncer {
	return &Syncer{
		Service:   svc,
		Validator: PayloadValidator{},
		Debouncer: NewControlPanelDebouncer(DefaultDebouncerDelay),
		DMCache:   NewDMChannelCache(DefaultDMCooldown),
		Guard:     NewInvalidRequestGuard(DefaultInvalidReqWindow, DefaultInvalidReqThreshold, DefaultMountCircuitFails),
		anchorQ:   make(map[snowflake.ID]*anchorQueue),
	}
}

// ProvisionBoardChannel creates a Forum or Text channel for a board and mounts it for guildID.
func (s *Syncer) ProvisionBoardChannel(
	ctx context.Context,
	client *bot.Client,
	guildID snowflake.ID,
	board bbs.Board,
	categoryDiscordID *snowflake.ID,
	wantForum bool,
	locale discord.Locale,
) (*bbs.BoardMount, ChannelCreatePlan, error) {
	if existing, err := s.Service.Store.GetBoardMountByGuildAndBoard(ctx, guildID, board.ID); err == nil && existing != nil {
		return existing, ChannelCreatePlan{UseForum: existing.IsForum}, bbs.ErrAlreadyExists
	}

	resolvedLocale := s.ResolveGuildLocale(ctx, client, guildID, locale)
	channelName := i18n.TranslateText(resolvedLocale, "components.bbs.sync.channel_name", map[string]any{
		"name": board.Name,
	})
	checker := NewPreflightChecker(NewClientGuildStateReader(client))
	plan, err := checker.CheckChannelCreate(guildID, channelName, board.Description, wantForum, categoryDiscordID)
	if err != nil {
		return nil, plan, err
	}

	overwrites := buildBoardOverwrites(guildID, client.ApplicationID)

	var parentID snowflake.ID
	if categoryDiscordID != nil {
		parentID = *categoryDiscordID
	}

	var ch discord.GuildChannel
	if plan.UseForum {
		ch, err = client.Rest.CreateGuildChannel(guildID, discord.GuildForumChannelCreate{
			Name:                 plan.Name,
			Topic:                plan.Topic,
			ParentID:             parentID,
			PermissionOverwrites: overwrites,
		})
	} else {
		ch, err = client.Rest.CreateGuildChannel(guildID, discord.GuildTextChannelCreate{
			Name:                 plan.Name,
			Topic:                plan.Topic,
			ParentID:             parentID,
			PermissionOverwrites: overwrites,
		})
	}
	if err != nil {
		return nil, plan, err
	}

	mountProvKey := board.ProviderKey
	if mountProvKey == "" {
		mountProvKey = bbs.DefaultProviderKey
	}
	mount := &bbs.BoardMount{
		ID:          uuidv7.New(),
		BoardID:     board.ID,
		ProviderKey: mountProvKey,
		GuildID:     guildID,
		ChannelID:   ch.ID(),
		Locale:      string(resolvedLocale),
		IsForum:     plan.UseForum,
		Active:      true,
		CreatedAt:   time.Now(),
	}

	guideMsg := RenderBoardGuideWithOptions(board, mount.ID, s.boardGuideOptions(board), resolvedLocale)
	if err := s.Validator.ValidateMessageCreate(guideMsg); err != nil {
		if delErr := client.Rest.DeleteChannel(ch.ID()); delErr != nil {
			slog.Warn("bbs failed to cleanup orphan channel after guide validation error", "channel_id", ch.ID(), "err", delErr)
		}
		return nil, plan, err
	}

	if plan.UseForum {
		var tags []snowflake.ID
		if fc, ok := ch.(discord.GuildForumChannel); ok {
			tags, _ = ResolveForumTags(fc)
		}
		post, err := client.Rest.CreatePostInThreadChannel(ch.ID(), discord.ThreadChannelPostCreate{
			Name:        plan.Name,
			Message:     guideMsg,
			AppliedTags: tags,
		})
		if err != nil {
			if delErr := client.Rest.DeleteChannel(ch.ID()); delErr != nil {
				slog.Warn("bbs failed to cleanup orphan forum channel", "channel_id", ch.ID(), "err", delErr)
			}
			return nil, plan, err
		}
		pinnedID := post.ID()
		mount.PinnedPostID = &pinnedID
		flags := discord.ChannelFlagPinned
		if _, pinErr := client.Rest.UpdateChannel(post.ID(), discord.GuildPostUpdate{Flags: &flags}); pinErr != nil {
			slog.Warn("bbs failed to pin board guide post", "channel_id", ch.ID(), "err", pinErr)
		}
	} else {
		msg, err := client.Rest.CreateMessage(ch.ID(), guideMsg)
		if err != nil {
			if delErr := client.Rest.DeleteChannel(ch.ID()); delErr != nil {
				slog.Warn("bbs failed to cleanup orphan text channel", "channel_id", ch.ID(), "err", delErr)
			}
			return nil, plan, err
		}
		mount.ControlMessageID = &msg.ID
	}

	if err := s.Service.Store.CreateBoardMount(ctx, mount); err != nil {
		if existing, gErr := s.Service.Store.GetBoardMountByChannel(ctx, ch.ID()); gErr == nil && existing != nil {
			return existing, plan, nil
		} else if errors.Is(gErr, bbs.ErrNotFound) {
			if delErr := client.Rest.DeleteChannel(ch.ID()); delErr != nil {
				slog.Warn("bbs failed to cleanup orphan channel after DB failure", "channel_id", ch.ID(), "err", delErr)
			}
		}
		return nil, plan, err
	}
	return mount, plan, nil
}

func buildBoardOverwrites(guildID, botID snowflake.ID) []discord.PermissionOverwrite {
	everyoneDeny := discord.PermissionSendMessages.Add(
		discord.PermissionSendMessagesInThreads,
		discord.PermissionCreatePublicThreads,
		discord.PermissionCreatePrivateThreads,
	)
	return []discord.PermissionOverwrite{
		discord.RolePermissionOverwrite{
			RoleID: guildID,
			Deny:   everyoneDeny,
		},
		discord.MemberPermissionOverwrite{
			UserID: botID,
			Allow: discord.PermissionViewChannel.Add(
				discord.PermissionSendMessages,
				discord.PermissionSendMessagesInThreads,
				discord.PermissionCreatePublicThreads,
				discord.PermissionCreatePrivateThreads,
				discord.PermissionManageThreads,
				discord.PermissionManageMessages,
				discord.PermissionReadMessageHistory,
			),
		},
	}
}

// PublishThread creates Discord mirrors across the source mount (synchronously) and other mounts (asynchronously).
// A failure or inactive state on the source mount does not prevent fanout to other active mounts.
func (s *Syncer) PublishThread(
	ctx context.Context,
	client *bot.Client,
	sourceMountID uuid.UUID,
	board bbs.Board,
	thread bbs.Thread,
	firstPost bbs.Post,
	locale discord.Locale,
) (snowflake.ID, snowflake.ID, error) {
	return s.publishThreadInternal(ctx, client, &sourceMountID, board, thread, firstPost, locale)
}

// FanoutThread idempotently mirrors a newly created thread across all active local mounts for board.
func (s *Syncer) FanoutThread(
	ctx context.Context,
	client *bot.Client,
	board bbs.Board,
	thread bbs.Thread,
	firstPost bbs.Post,
	locale discord.Locale,
) {
	_, _, _ = s.publishThreadInternal(ctx, client, nil, board, thread, firstPost, locale)
}

func (s *Syncer) publishThreadInternal(
	ctx context.Context,
	client *bot.Client,
	sourceMountID *uuid.UUID,
	board bbs.Board,
	thread bbs.Thread,
	firstPost bbs.Post,
	locale discord.Locale,
) (snowflake.ID, snowflake.ID, error) {
	mounts, err := s.Service.Store.ListActiveBoardMountsByBoard(ctx, board.ID)
	if err != nil {
		return 0, 0, err
	}

	var srcChannelID, srcMsgID snowflake.ID
	var srcErr error
	var sourceMatched bool
	var otherMounts []bbs.BoardMount
	for _, m := range mounts {
		if sourceMountID != nil && m.ID == *sourceMountID {
			sourceMatched = true
			chID, mID, err := s.mirrorNewThreadToMount(ctx, client, m, board, thread, firstPost, locale)
			if err != nil {
				srcErr = err
			} else {
				srcChannelID, srcMsgID = chID, mID
			}
		} else {
			otherMounts = append(otherMounts, m)
		}
	}
	if sourceMountID != nil && !sourceMatched && srcErr == nil {
		srcErr = ErrSourceMountInactive
	}

	if len(otherMounts) > 0 {
		fanFn := func() {
			s.fanout(otherMounts, func(m bbs.BoardMount) {
				if _, _, err := s.mirrorNewThreadToMount(s.backgroundCtx(), client, m, board, thread, firstPost, locale); err != nil {
					slog.Warn("bbs fanout thread mirror failed", "mount_id", m.ID, "guild_id", m.GuildID, "err", err)
				}
			})
		}
		if sourceMountID != nil {
			go fanFn()
		} else {
			fanFn()
		}
	}
	if srcErr != nil {
		return 0, 0, srcErr
	}
	return srcChannelID, srcMsgID, nil
}

func (s *Syncer) mirrorNewThreadToMount(
	ctx context.Context,
	client *bot.Client,
	mount bbs.BoardMount,
	board bbs.Board,
	thread bbs.Thread,
	firstPost bbs.Post,
	locale discord.Locale,
) (snowflake.ID, snowflake.ID, error) {
	allowed, probeSeq, release := s.Guard.AcquireMountWithProbe(mount.ID, time.Now())
	if !allowed {
		return 0, 0, errors.New("sync skipped due to circuit breaker or invalid-request throttle")
	}
	defer release()
	return s.mirrorNewThreadToMountLocked(ctx, client, mount, board, thread, firstPost, locale, probeSeq)
}

func (s *Syncer) mirrorNewThreadToMountLocked(
	ctx context.Context,
	client *bot.Client,
	mount bbs.BoardMount,
	board bbs.Board,
	thread bbs.Thread,
	firstPost bbs.Post,
	locale discord.Locale,
	probeSeq uint64,
) (snowflake.ID, snowflake.ID, error) {
	mtKey := mountThreadKey{mountID: mount.ID, threadID: thread.ID}
	var (
		discordThreadID   snowflake.ID
		firstMsgID        snowflake.ID
		mirror            *bbs.ThreadMirror
		mountLocale       discord.Locale
		createdTextThread bool
		reusedExisting    bool
		mirrorErr         error
	)
	func() {
		s.mountThreadLocks.Lock(mtKey)
		defer s.mountThreadLocks.Unlock(mtKey)

		if existing, err := s.Service.Store.GetThreadMirrorByMountAndThread(ctx, mount.ID, thread.ID); err == nil && existing != nil {
			discordThreadID = existing.DiscordThreadID
			if pm, pErr := s.Service.Store.GetPostMirrorByPostAndGuild(ctx, firstPost.ID, mount.GuildID); pErr == nil && pm != nil {
				firstMsgID = pm.DiscordMessageID
			}
			reusedExisting = true
			return
		}

		mountLocale = s.resolveMountLocaleWithFallback(ctx, client, mount, locale)

		msgCreate := RenderPostMessageCreate(firstPost, thread, nil, mountLocale)
		if err := s.Validator.ValidateMessageCreate(msgCreate); err != nil {
			mirrorErr = err
			return
		}
		title := TruncateRunes(thread.Title, MaxChannelNameRunes)

		if mount.IsForum {
			var tags []snowflake.ID
			if fc, ok := client.Caches.GuildForumChannel(mount.ChannelID); ok {
				var tErr error
				tags, tErr = ResolveForumTags(fc)
				if tErr != nil {
					mirrorErr = tErr
					return
				}
			}
			tp, err := client.Rest.CreatePostInThreadChannel(mount.ChannelID, discord.ThreadChannelPostCreate{
				Name:                title,
				AutoArchiveDuration: discord.AutoArchiveDuration24h,
				Message:             msgCreate,
				AppliedTags:         tags,
			})
			if err != nil {
				s.handleMountRESTError(ctx, mount.ID, probeSeq, err)
				mirrorErr = err
				return
			}
			discordThreadID = tp.ID()
			firstMsgID = tp.Message.ID
			if firstMsgID == 0 {
				firstMsgID = tp.ID()
			}
		} else {
			gt, err := client.Rest.CreateThread(mount.ChannelID, discord.GuildPublicThreadCreate{
				Name:                title,
				AutoArchiveDuration: discord.AutoArchiveDuration24h,
			})
			if err != nil {
				s.handleMountRESTError(ctx, mount.ID, probeSeq, err)
				mirrorErr = err
				return
			}
			discordThreadID = gt.ID()
			m, err := client.Rest.CreateMessage(discordThreadID, msgCreate)
			if err != nil {
				s.Guard.RecordError(uuid.Nil, err, time.Now())
				if delErr := client.Rest.DeleteChannel(discordThreadID); delErr != nil {
					slog.Warn("bbs failed to cleanup orphan discord thread after OP send failure", "discord_thread_id", discordThreadID, "err", delErr)
				}
				mirrorErr = err
				return
			}
			firstMsgID = m.ID
			createdTextThread = true
		}

		s.Guard.RecordMountSuccess(mount.ID)

		mirror = &bbs.ThreadMirror{
			ID:              uuidv7.New(),
			ThreadID:        thread.ID,
			BoardMountID:    mount.ID,
			GuildID:         mount.GuildID,
			DiscordThreadID: discordThreadID,
			SyncedUpToRes:   firstPost.ResNumber,
			CreatedAt:       time.Now(),
		}
		postMirror := &bbs.PostMirror{
			ID:               uuidv7.New(),
			PostID:           firstPost.ID,
			ThreadID:         thread.ID,
			ResNumber:        firstPost.ResNumber,
			ThreadMirrorID:   mirror.ID,
			GuildID:          mount.GuildID,
			DiscordMessageID: firstMsgID,
			AboneSynced:      firstPost.Abone,
			CreatedAt:        time.Now(),
		}
		if err := s.Service.Store.CreateThreadAndPostMirror(ctx, mirror, postMirror); err != nil {
			if delErr := client.Rest.DeleteChannel(discordThreadID); delErr != nil {
				slog.Warn("bbs failed to cleanup orphan discord thread after mirror save error", "discord_thread_id", discordThreadID, "err", delErr)
			}
			mirrorErr = err
			return
		}
	}()
	if mirrorErr != nil {
		return 0, 0, mirrorErr
	}
	if reusedExisting {
		return discordThreadID, firstMsgID, nil
	}

	if createdTextThread {
		s.repositionBoardTextGuide(ctx, client, mount, board, mountLocale)
	}
	s.scheduleControlPanel(client, mirror, board, thread, mountLocale)
	return discordThreadID, firstMsgID, nil
}

// PublishPost mirrors a newly created reply to the source guild synchronously and other subscribed guilds asynchronously.
// Source mount failure or deactivation does not stop other mounts, watcher DMs, or archive locking.
func (s *Syncer) PublishPost(
	ctx context.Context,
	client *bot.Client,
	sourceMountID uuid.UUID,
	board bbs.Board,
	thread bbs.Thread,
	post bbs.Post,
	backwardRefs []uint32,
	locale discord.Locale,
) (snowflake.ID, snowflake.ID, error) {
	return s.publishPostInternal(ctx, client, &sourceMountID, board, thread, post, backwardRefs, locale)
}

// FanoutPost idempotently mirrors a reply across all active local mounts, notifies watchers, and handles archives.
func (s *Syncer) FanoutPost(
	ctx context.Context,
	client *bot.Client,
	board bbs.Board,
	thread bbs.Thread,
	post bbs.Post,
	backwardRefs []uint32,
	locale discord.Locale,
) {
	_, _, _ = s.publishPostInternal(ctx, client, nil, board, thread, post, backwardRefs, locale)
}

func (s *Syncer) publishPostInternal(
	ctx context.Context,
	client *bot.Client,
	sourceMountID *uuid.UUID,
	board bbs.Board,
	thread bbs.Thread,
	post bbs.Post,
	backwardRefs []uint32,
	locale discord.Locale,
) (snowflake.ID, snowflake.ID, error) {
	mounts, err := s.Service.Store.ListActiveBoardMountsByBoard(ctx, board.ID)
	if err != nil {
		return 0, 0, err
	}

	var srcThreadID, srcMsgID snowflake.ID
	var srcErr error
	var sourceMatched bool
	var otherMounts []bbs.BoardMount
	var mirrorMu sync.Mutex
	mirroredByGuild := make(map[snowflake.ID]mirroredPostRef, len(mounts))
	recordMirror := func(guildID, threadID, msgID snowflake.ID) {
		if guildID == 0 || threadID == 0 || msgID == 0 {
			return
		}
		mirrorMu.Lock()
		mirroredByGuild[guildID] = mirroredPostRef{threadID: threadID, msgID: msgID}
		mirrorMu.Unlock()
	}
	for _, m := range mounts {
		if sourceMountID != nil && m.ID == *sourceMountID {
			sourceMatched = true
			tID, mID, err := s.mirrorPostToMount(ctx, client, m, board, thread, post, backwardRefs, locale)
			if err != nil {
				srcErr = err
			} else {
				srcThreadID, srcMsgID = tID, mID
				recordMirror(m.GuildID, tID, mID)
			}
		} else {
			otherMounts = append(otherMounts, m)
		}
	}
	if sourceMountID != nil && !sourceMatched && srcErr == nil {
		srcErr = ErrSourceMountInactive
	}

	hitMaxRes := post.ResNumber >= thread.Rules.Normalize().MaxRes
	postSyncFn := func() {
		if len(otherMounts) > 0 {
			s.fanout(otherMounts, func(m bbs.BoardMount) {
				tID, mID, err := s.mirrorPostToMount(s.backgroundCtx(), client, m, board, thread, post, backwardRefs, locale)
				if err != nil {
					slog.Warn("bbs fanout post mirror failed", "mount_id", m.ID, "guild_id", m.GuildID, "err", err)
					return
				}
				recordMirror(m.GuildID, tID, mID)
			})
		}
		go s.notifyWatchers(s.backgroundCtx(), client, board, thread, post, mirroredByGuild)
		if thread.Status == bbs.ThreadStatusArchived {
			s.SyncArchive(s.backgroundCtx(), client, board, thread, hitMaxRes)
		}
	}
	if sourceMountID != nil {
		go postSyncFn()
	} else {
		postSyncFn()
	}

	if srcErr != nil {
		return 0, 0, srcErr
	}
	return srcThreadID, srcMsgID, nil
}

// EnsureThreadMirror lazily creates a Discord thread mirror on mount for a pre-existing thread.
func (s *Syncer) EnsureThreadMirror(
	ctx context.Context,
	client *bot.Client,
	mount bbs.BoardMount,
	board bbs.Board,
	thread bbs.Thread,
	excludeTrailingRes uint32,
	locale discord.Locale,
) (*bbs.ThreadMirror, error) {
	return s.ensureThreadMirror(ctx, client, mount, board, thread, excludeTrailingRes, locale, true, 0)
}

func (s *Syncer) ensureThreadMirror(
	ctx context.Context,
	client *bot.Client,
	mount bbs.BoardMount,
	board bbs.Board,
	thread bbs.Thread,
	excludeTrailingRes uint32,
	locale discord.Locale,
	acquireGuard bool,
	probeSeq uint64,
) (*bbs.ThreadMirror, error) {
	if existing, err := s.Service.Store.GetThreadMirrorByMountAndThread(ctx, mount.ID, thread.ID); err == nil {
		return existing, nil
	}
	posts, err := s.Service.ListPosts(ctx, thread.ID, 0, 1)
	if err != nil || len(posts) == 0 {
		return nil, fmt.Errorf("failed to load OP for lazy mirror: %w", err)
	}
	op := posts[0]
	if acquireGuard {
		if _, _, err := s.mirrorNewThreadToMount(ctx, client, mount, board, thread, op, locale); err != nil {
			return nil, err
		}
	} else {
		if _, _, err := s.mirrorNewThreadToMountLocked(ctx, client, mount, board, thread, op, locale, probeSeq); err != nil {
			return nil, err
		}
	}
	mirror, err := s.Service.Store.GetThreadMirrorByMountAndThread(ctx, mount.ID, thread.ID)
	if err != nil {
		return nil, err
	}

	// If pre-existing replies exist before excludeTrailingRes, insert the lazy-mirror catchup banner.
	lastPrior := thread.ResCount
	if excludeTrailingRes > 1 && excludeTrailingRes-1 < lastPrior {
		lastPrior = excludeTrailingRes - 1
	} else if excludeTrailingRes == 0 {
		lastPrior = thread.ResCount
	}
	if lastPrior >= 2 {
		mountLocale := s.resolveMountLocaleWithFallback(ctx, client, mount, locale)
		banner := RenderLazyCatchupBanner(thread.ID, 2, lastPrior, mountLocale)
		if vErr := s.Validator.ValidateMessageCreate(banner); vErr == nil {
			sendErr := WithUnarchiveRetry(client, mirror.DiscordThreadID, func() error {
				_, err := client.Rest.CreateMessage(mirror.DiscordThreadID, banner)
				return err
			})
			if sendErr == nil {
				mirror.SyncedUpToRes = lastPrior
				_ = s.Service.Store.AdvanceThreadMirrorSync(ctx, mirror.ID, lastPrior)
			} else {
				s.Guard.RecordError(uuid.Nil, sendErr, time.Now())
			}
		}
	}
	return mirror, nil
}

func (s *Syncer) acquirePostSyncTurn(ctx context.Context, key mountThreadKey, resNumber uint32) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.postSyncMu.Lock()
	if s.postSyncQ == nil {
		s.postSyncQ = make(map[mountThreadKey]*postSyncQueue)
	}
	q, ok := s.postSyncQ[key]
	if !ok {
		q = &postSyncQueue{}
		s.postSyncQ[key] = q
	}
	if !q.running {
		q.running = true
		s.postSyncMu.Unlock()
		return func() { s.releasePostSyncTurn(key, q) }, nil
	}

	s.postSyncSeq++
	w := &postSyncWaiter{
		resNumber: resNumber,
		seq:       s.postSyncSeq,
		ready:     make(chan struct{}),
		index:     -1,
	}
	heap.Push(&q.waiters, w)
	s.postSyncMu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			s.releasePostSyncTurn(key, q)
			return nil, err
		}
		return func() { s.releasePostSyncTurn(key, q) }, nil
	case <-ctx.Done():
		s.postSyncMu.Lock()
		if w.granted {
			s.postSyncMu.Unlock()
			s.releasePostSyncTurn(key, q)
			return nil, ctx.Err()
		}
		if w.index >= 0 {
			heap.Remove(&q.waiters, w.index)
		}
		if !q.running && len(q.waiters) == 0 && s.postSyncQ[key] == q {
			delete(s.postSyncQ, key)
		}
		s.postSyncMu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *Syncer) releasePostSyncTurn(key mountThreadKey, q *postSyncQueue) {
	s.postSyncMu.Lock()
	defer s.postSyncMu.Unlock()

	if len(q.waiters) > 0 {
		next := heap.Pop(&q.waiters).(*postSyncWaiter)
		next.granted = true
		close(next.ready)
		return
	}
	q.running = false
	if s.postSyncQ[key] == q {
		delete(s.postSyncQ, key)
	}
}

func (s *Syncer) postSyncQueueLen() int {
	s.postSyncMu.Lock()
	defer s.postSyncMu.Unlock()
	return len(s.postSyncQ)
}

func (s *Syncer) mirrorPostToMount(
	ctx context.Context,
	client *bot.Client,
	mount bbs.BoardMount,
	board bbs.Board,
	thread bbs.Thread,
	post bbs.Post,
	backwardRefs []uint32,
	locale discord.Locale,
) (snowflake.ID, snowflake.ID, error) {
	releaseTurn, err := s.acquirePostSyncTurn(ctx, mountThreadKey{mountID: mount.ID, threadID: thread.ID}, post.ResNumber)
	if err != nil {
		return 0, 0, err
	}
	defer releaseTurn()

	allowed, probeSeq, release := s.Guard.AcquireMountWithProbe(mount.ID, time.Now())
	if !allowed {
		return 0, 0, errors.New("sync skipped due to circuit breaker or invalid-request throttle")
	}
	defer release()

	mirror, err := s.ensureThreadMirror(ctx, client, mount, board, thread, post.ResNumber, locale, false, probeSeq)
	if err != nil {
		return 0, 0, err
	}
	if existingPM, pmErr := s.Service.Store.GetPostMirrorByPostAndGuild(ctx, post.ID, mount.GuildID); pmErr == nil && existingPM != nil {
		if post.ResNumber == mirror.SyncedUpToRes+1 {
			if newWatermark, advErr := s.Service.Store.AdvanceThreadMirrorSyncContiguous(ctx, mirror.ID, post.ResNumber); advErr == nil {
				mirror.SyncedUpToRes = newWatermark
			}
		}
		return mirror.DiscordThreadID, existingPM.DiscordMessageID, nil
	}

	mountLocale := s.resolveMountLocaleWithFallback(ctx, client, mount, locale)

	var preloadAnchors []uint32
	if !post.Abone {
		preloadAnchors = bbs.ExtractAnchors(post.Body, thread.Rules.Normalize().MaxRes)
	}
	resolveURL := s.guildURLResolver(ctx, thread.ID, mount.GuildID, mirror.DiscordThreadID, preloadAnchors...)
	msgCreate := RenderPostMessageCreate(post, thread, resolveURL, mountLocale)
	if err := s.Validator.ValidateMessageCreate(msgCreate); err != nil {
		return 0, 0, err
	}

	var sent *discord.Message
	latestThread := thread
	var sendMirrorErr error
	var alreadyMirrored bool
	func() {
		s.threadEditLocks.Lock(mirror.DiscordThreadID)
		defer s.threadEditLocks.Unlock(mirror.DiscordThreadID)

		if existingPM, pmErr := s.Service.Store.GetPostMirrorByPostAndGuild(ctx, post.ID, mount.GuildID); pmErr == nil && existingPM != nil {
			alreadyMirrored = true
			sent = &discord.Message{ID: existingPM.DiscordMessageID}
			if post.ResNumber == mirror.SyncedUpToRes+1 {
				if newWatermark, advErr := s.Service.Store.AdvanceThreadMirrorSyncContiguous(ctx, mirror.ID, post.ResNumber); advErr == nil {
					mirror.SyncedUpToRes = newWatermark
				}
			}
			return
		}

		sendErr := WithUnarchiveRetry(client, mirror.DiscordThreadID, func() error {
			var cErr error
			sent, cErr = client.Rest.CreateMessage(mirror.DiscordThreadID, msgCreate)
			return cErr
		})
		if sendErr != nil {
			if IsJSONError(sendErr, JSONErrUnknownChannel) || HTTPStatusCode(sendErr) == 404 {
				s.Guard.RecordError(uuid.Nil, sendErr, time.Now())
				slog.Warn("bbs deleting missing child thread mirror after 404", "mirror_id", mirror.ID, "discord_thread_id", mirror.DiscordThreadID, "err", sendErr)
				_ = s.Service.Store.DeleteThreadMirror(ctx, mirror.ID)
			} else {
				s.handleMountRESTError(ctx, mount.ID, probeSeq, sendErr)
			}
			sendMirrorErr = sendErr
			return
		}
		s.Guard.RecordMountSuccess(mount.ID)

		if dbErr := s.Service.Store.CreatePostMirror(ctx, &bbs.PostMirror{
			ID:               uuidv7.New(),
			PostID:           post.ID,
			ThreadID:         thread.ID,
			ResNumber:        post.ResNumber,
			ThreadMirrorID:   mirror.ID,
			GuildID:          mount.GuildID,
			DiscordMessageID: sent.ID,
			AboneSynced:      post.Abone,
			CreatedAt:        time.Now(),
		}); dbErr != nil {
			if delErr := client.Rest.DeleteMessage(mirror.DiscordThreadID, sent.ID); delErr != nil {
				slog.Warn("bbs failed to cleanup orphan discord message after post mirror save error",
					"discord_thread_id", mirror.DiscordThreadID,
					"discord_message_id", sent.ID,
					"post_id", post.ID,
					"err", delErr)
			}
			sendMirrorErr = dbErr
			return
		}

		if newWatermark, advErr := s.Service.Store.AdvanceThreadMirrorSyncContiguous(ctx, mirror.ID, post.ResNumber); advErr != nil {
			slog.Warn("bbs failed to advance thread mirror contiguous sync watermark",
				"mirror_id", mirror.ID,
				"res_number", post.ResNumber,
				"err", advErr)
		} else {
			mirror.SyncedUpToRes = newWatermark
		}

		if freshTh, tErr := s.Service.GetThread(ctx, thread.ID); tErr == nil && freshTh != nil {
			latestThread = *freshTh
		}
		if latestThread.Status == bbs.ThreadStatusArchived {
			if archErr := ArchiveAndLockThread(client, mirror.DiscordThreadID, mount.IsForum); archErr != nil {
				slog.Warn("bbs failed to restore archived thread lock after late reply sync", "discord_thread_id", mirror.DiscordThreadID, "err", archErr)
			}
		}
	}()
	if sendMirrorErr != nil {
		return 0, 0, sendMirrorErr
	}
	if alreadyMirrored {
		return mirror.DiscordThreadID, sent.ID, nil
	}

	// Schedule debounced floating control panel move only if thread remains active.
	if latestThread.Status == bbs.ThreadStatusActive {
		s.scheduleControlPanel(client, mirror, board, latestThread, mountLocale)
	}

	// Pace forward-anchor updates (without GET) up to MaxForwardAnchorEditsPerPost.
	if len(backwardRefs) > 0 {
		s.enqueueAnchorUpdates(client, mount.GuildID, mirror.DiscordThreadID, latestThread, backwardRefs, mountLocale)
	}

	return mirror.DiscordThreadID, sent.ID, nil
}

func (s *Syncer) scheduleControlPanel(client *bot.Client, mirror *bbs.ThreadMirror, board bbs.Board, thread bbs.Thread, locale discord.Locale) {
	mirrorCopy := *mirror
	boardCopy := board
	s.Debouncer.Schedule(mirror.ID, func() {
		ctx := s.backgroundCtx()
		if s.Guard.IsThrottled(time.Now()) {
			return
		}
		s.threadEditLocks.Lock(mirrorCopy.DiscordThreadID)
		defer s.threadEditLocks.Unlock(mirrorCopy.DiscordThreadID)

		latestMirror, err := s.Service.Store.GetThreadMirror(ctx, mirrorCopy.ID)
		if err != nil {
			return
		}
		if mount, mErr := s.Service.Store.GetBoardMount(ctx, latestMirror.BoardMountID); mErr != nil || !mount.Active {
			return
		}
		latestThread, err := s.Service.GetThread(ctx, thread.ID)
		if err != nil || latestThread.Status != bbs.ThreadStatusActive {
			return
		}
		panelMsg := RenderThreadControlPanelWithOptions(latestMirror.ID, *latestThread, s.threadControlPanelOptions(boardCopy), locale)
		if err := s.Validator.ValidateMessageCreate(panelMsg); err != nil {
			return
		}
		oldControlID := latestMirror.ControlMessageID
		var createdID snowflake.ID
		sendErr := WithUnarchiveRetry(client, latestMirror.DiscordThreadID, func() error {
			sent, cErr := client.Rest.CreateMessage(latestMirror.DiscordThreadID, panelMsg)
			if cErr != nil {
				return cErr
			}
			createdID = sent.ID
			return nil
		})
		if sendErr != nil {
			s.Guard.RecordError(uuid.Nil, sendErr, time.Now())
			return
		}
		if dbErr := s.Service.Store.UpdateThreadMirrorControl(ctx, latestMirror.ID, &createdID); dbErr != nil {
			_ = client.Rest.DeleteMessage(latestMirror.DiscordThreadID, createdID)
			return
		}
		if oldControlID != nil && *oldControlID != createdID {
			if delErr := client.Rest.DeleteMessage(latestMirror.DiscordThreadID, *oldControlID); delErr != nil {
				s.Guard.RecordError(uuid.Nil, delErr, time.Now())
			}
		}
	})
}

func (s *Syncer) enqueueAnchorUpdates(
	client *bot.Client,
	guildID snowflake.ID,
	discordThreadID snowflake.ID,
	thread bbs.Thread,
	refResNums []uint32,
	locale discord.Locale,
) {
	limit := min(len(refResNums), MaxForwardAnchorEditsPerPost)
	targets := slices.Clone(refResNums[:limit])

	s.anchorMu.Lock()
	q, ok := s.anchorQ[discordThreadID]
	if !ok {
		q = &anchorQueue{}
		s.anchorQ[discordThreadID] = q
	}
	if len(q.jobs) >= 32 {
		s.anchorMu.Unlock()
		slog.Warn("bbs anchor update queue full; skipping backpatch", "discord_thread_id", discordThreadID)
		return
	}
	q.jobs = append(q.jobs, anchorItem{
		client:  client,
		guildID: guildID,
		thread:  thread,
		resNums: targets,
		locale:  locale,
	})
	if !q.running {
		q.running = true
		go s.runAnchorWorker(discordThreadID, q)
	}
	s.anchorMu.Unlock()
}

func (s *Syncer) runAnchorWorker(discordThreadID snowflake.ID, q *anchorQueue) {
	for {
		s.anchorMu.Lock()
		if len(q.jobs) == 0 {
			q.running = false
			delete(s.anchorQ, discordThreadID)
			s.anchorMu.Unlock()
			return
		}
		job := q.jobs[0]
		q.jobs[0] = anchorItem{}
		q.jobs = q.jobs[1:]
		s.anchorMu.Unlock()

		s.processAnchorJob(discordThreadID, job)
	}
}

func (s *Syncer) processAnchorJob(discordThreadID snowflake.ID, job anchorItem) {
	ctx := s.backgroundCtx()
	if s.Guard.IsThrottled(time.Now()) {
		return
	}
	prov, err := s.Service.Registry.Get(job.thread.ProviderKey)
	if err != nil {
		return
	}
	maxRes := job.thread.Rules.Normalize().MaxRes
	for _, resNum := range job.resNums {
		func() {
			s.threadEditLocks.Lock(discordThreadID)
			defer s.threadEditLocks.Unlock(discordThreadID)
			if s.Guard.IsThrottled(time.Now()) {
				return
			}
			post, err := prov.GetPostByNumber(ctx, job.thread.ID, resNum)
			if err != nil || post.Abone {
				return
			}
			pm, err := s.Service.Store.GetPostMirrorByPostAndGuild(ctx, post.ID, job.guildID)
			if err != nil {
				return
			}
			preloadAnchors := bbs.ExtractAnchors(post.Body, maxRes)
			resolveURL := s.guildURLResolver(ctx, job.thread.ID, job.guildID, discordThreadID, preloadAnchors...)
			mu := RenderPostMessageUpdate(*post, job.thread, resolveURL, job.locale)
			if err := s.Validator.ValidateMessageUpdate(mu, true); err != nil {
				return
			}
			wasArchived, editErr := WithUnarchiveRetryState(job.client, discordThreadID, func() error {
				_, uErr := job.client.Rest.UpdateMessage(discordThreadID, pm.DiscordMessageID, mu)
				return uErr
			})
			if editErr != nil {
				s.Guard.RecordError(uuid.Nil, editErr, time.Now())
			}
			latestTh, thErr := prov.GetThread(ctx, job.thread.ID)
			if (thErr == nil && latestTh.Status == bbs.ThreadStatusArchived) || wasArchived {
				isForum := false
				if tm, tmErr := s.Service.Store.GetThreadMirrorByDiscordThread(ctx, discordThreadID); tmErr == nil && tm != nil {
					if m, mErr := s.Service.Store.GetBoardMount(ctx, tm.BoardMountID); mErr == nil && m != nil {
						isForum = m.IsForum
					}
				}
				if thErr == nil && latestTh.Status == bbs.ThreadStatusArchived {
					if archErr := ArchiveAndLockThread(job.client, discordThreadID, isForum); archErr != nil {
						s.Guard.RecordError(uuid.Nil, archErr, time.Now())
					}
				} else if wasArchived {
					if archErr := ArchiveThreadOnly(job.client, discordThreadID, isForum); archErr != nil {
						s.Guard.RecordError(uuid.Nil, archErr, time.Now())
					}
				}
			}
		}()
	}
}

// SyncAbone updates all Discord mirror messages of a soft-deleted post and returns any non-404 errors.
func (s *Syncer) SyncAbone(ctx context.Context, client *bot.Client, post bbs.Post, thread bbs.Thread) error {
	mirrors, err := s.Service.Store.ListPostMirrorsByPost(ctx, post.ID)
	if err != nil {
		slog.Error("bbs failed to list post mirrors for abone", "post_id", post.ID, "err", err)
		return err
	}
	if client == nil || len(mirrors) == 0 {
		return nil
	}
	post.Abone = true
	var errs []error
	for _, pm := range mirrors {
		if pm.AboneSynced {
			continue
		}
		tm, err := s.Service.Store.GetThreadMirror(ctx, pm.ThreadMirrorID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var mountLocale discord.Locale
		isForum := false
		if mount, mErr := s.Service.Store.GetBoardMount(ctx, tm.BoardMountID); mErr == nil {
			mountLocale = s.ResolveMountLocale(ctx, client, *mount)
			isForum = mount.IsForum
		} else {
			mountLocale = s.ResolveGuildLocale(ctx, client, pm.GuildID, i18n.DefaultLocale())
		}
		mu := RenderPostMessageUpdate(post, thread, nil, mountLocale)
		if err := s.Validator.ValidateMessageUpdate(mu, true); err != nil {
			errs = append(errs, err)
			continue
		}

		mirrorFailed := false
		s.threadEditLocks.Lock(tm.DiscordThreadID)
		wasArchived, editErr := WithUnarchiveRetryState(client, tm.DiscordThreadID, func() error {
			_, uErr := client.Rest.UpdateMessage(tm.DiscordThreadID, pm.DiscordMessageID, mu)
			return uErr
		})
		if editErr != nil {
			s.Guard.RecordError(uuid.Nil, editErr, time.Now())
			slog.Warn("bbs failed to sync abone message", "mirror_id", pm.ID, "err", editErr)
			if !IsJSONError(editErr, JSONErrUnknownChannel) && !IsJSONError(editErr, JSONErrUnknownMessage) && HTTPStatusCode(editErr) != 404 {
				errs = append(errs, editErr)
				mirrorFailed = true
			}
		}
		if thread.Status == bbs.ThreadStatusArchived {
			if archErr := ArchiveAndLockThread(client, tm.DiscordThreadID, isForum); archErr != nil {
				s.Guard.RecordError(uuid.Nil, archErr, time.Now())
				if !IsJSONError(archErr, JSONErrUnknownChannel) && HTTPStatusCode(archErr) != 404 {
					errs = append(errs, archErr)
					mirrorFailed = true
				}
			}
		} else if wasArchived {
			if archErr := ArchiveThreadOnly(client, tm.DiscordThreadID, isForum); archErr != nil {
				s.Guard.RecordError(uuid.Nil, archErr, time.Now())
				if !IsJSONError(archErr, JSONErrUnknownChannel) && HTTPStatusCode(archErr) != 404 {
					errs = append(errs, archErr)
					mirrorFailed = true
				}
			}
		}
		if !mirrorFailed {
			if markErr := s.Service.Store.MarkPostMirrorAboneSynced(ctx, pm.ID); markErr != nil {
				slog.Warn("bbs failed to mark post mirror abone synced", "mirror_id", pm.ID, "err", markErr)
			}
		}
		s.threadEditLocks.Unlock(tm.DiscordThreadID)
	}
	return errors.Join(errs...)
}

// SyncArchive posts the 1001/archive warehouse notices and locks+archives every Discord mirror of thread.
func (s *Syncer) SyncArchive(ctx context.Context, client *bot.Client, board bbs.Board, thread bbs.Thread, hitMaxRes bool) {
	mirrors, err := s.Service.Store.ListThreadMirrorsByThread(ctx, thread.ID)
	if err != nil {
		slog.Error("bbs failed to list thread mirrors for archive", "thread_id", thread.ID, "err", err)
		return
	}
	mounts, _ := s.Service.Store.ListActiveBoardMountsByBoard(ctx, board.ID)
	mountMap := make(map[uuid.UUID]bbs.BoardMount, len(mounts))
	for _, m := range mounts {
		mountMap[m.ID] = m
	}

	for _, mirror := range mirrors {
		if !SafeExecuteCtx(ctx) {
			return
		}
		mount, hasMount := mountMap[mirror.BoardMountID]
		mountLocale := i18n.DefaultLocale()
		if hasMount {
			mountLocale = s.ResolveMountLocale(ctx, client, mount)
		} else {
			mountLocale = s.ResolveGuildLocale(ctx, client, mirror.GuildID, i18n.DefaultLocale())
		}

		s.threadEditLocks.Lock(mirror.DiscordThreadID)
		latestMirror := mirror
		if fresh, gErr := s.Service.Store.GetThreadMirror(ctx, mirror.ID); gErr == nil && fresh != nil {
			latestMirror = *fresh
		}
		if latestMirror.ControlMessageID != nil || !latestMirror.ArchivedSynced {
			_ = WithUnarchiveRetry(client, latestMirror.DiscordThreadID, func() error {
				if latestMirror.ControlMessageID != nil {
					delErr := client.Rest.DeleteMessage(latestMirror.DiscordThreadID, *latestMirror.ControlMessageID)
					if delErr == nil || IsJSONError(delErr, JSONErrUnknownMessage) || IsJSONError(delErr, JSONErrUnknownChannel) || HTTPStatusCode(delErr) == 404 {
						_ = s.Service.Store.UpdateThreadMirrorControl(ctx, latestMirror.ID, nil)
					} else {
						s.Guard.RecordError(uuid.Nil, delErr, time.Now())
						slog.Warn("bbs failed to delete control panel during archive sync", "mirror_id", latestMirror.ID, "msg_id", *latestMirror.ControlMessageID, "err", delErr)
					}
				}
				if !latestMirror.ArchivedSynced {
					if transitioned, mErr := s.Service.Store.MarkThreadMirrorArchivedSynced(ctx, latestMirror.ID); mErr == nil && !transitioned {
						return nil
					}
					if hitMaxRes {
						overMsg := RenderOver1000Message(thread, mountLocale)
						if err := s.Validator.ValidateMessageCreate(overMsg); err == nil {
							_, _ = client.Rest.CreateMessage(latestMirror.DiscordThreadID, overMsg)
						}
					}
					archMsg := RenderArchivedNotice(mountLocale)
					if err := s.Validator.ValidateMessageCreate(archMsg); err == nil {
						_, _ = client.Rest.CreateMessage(latestMirror.DiscordThreadID, archMsg)
					}
				}
				return nil
			})
		}
		isForum := mount.IsForum
		if !hasMount {
			if mRow, mErr := s.Service.Store.GetBoardMount(ctx, mirror.BoardMountID); mErr == nil && mRow != nil {
				isForum = mRow.IsForum
			}
		}
		if err := ArchiveAndLockThread(client, latestMirror.DiscordThreadID, isForum); err != nil {
			slog.Warn("bbs failed to archive/lock discord thread", "discord_thread_id", latestMirror.DiscordThreadID, "err", err)
		}
		s.threadEditLocks.Unlock(mirror.DiscordThreadID)
	}
}

// RunDatOchiCheck archives stale threads across moderate-capable providers and syncs Discord locks.
func (s *Syncer) RunDatOchiCheck(ctx context.Context, client *bot.Client) error {
	now := time.Now()
	if s.Service != nil {
		s.Service.PruneRateLimits(now)
	}
	if s.Guard.IsThrottled(now) {
		return nil
	}
	for _, p := range s.Service.Registry.All() {
		if !p.Capabilities().CanModerate {
			continue
		}
		stale, err := p.ListStaleThreads(ctx, now)
		if err != nil {
			slog.Error("bbs failed to list stale threads", "provider", p.Key(), "err", err)
			continue
		}
		for _, th := range stale {
			board, archived, err := s.Service.ArchiveStaleThread(ctx, th.ID)
			if err != nil {
				slog.Warn("bbs failed to archive stale thread", "thread_id", th.ID, "err", err)
				continue
			}
			s.SyncArchive(ctx, client, *board, *archived, archived.ResCount >= archived.Rules.Normalize().MaxRes)
		}
	}
	return nil
}

// HandleMessageUpdate removes MediaGallery previews if Discord ContentScanMetadata flags harmful media.
func (s *Syncer) HandleMessageUpdate(ctx context.Context, client *bot.Client, event *events.GuildMessageUpdate) {
	if event == nil || client == nil {
		return
	}
	chNSFW := false
	if ch, ok := client.Caches.GuildMessageChannel(event.ChannelID); ok {
		chNSFW = ch.NSFW()
	}
	if !HasFlaggedMediaScan(event.Message, chNSFW) {
		return
	}
	pm, err := s.Service.Store.GetPostMirrorByDiscordMessage(ctx, event.MessageID)
	if err != nil {
		return
	}
	aboned, thread, err := s.Service.AbonePostSystem(ctx, pm.PostID, "media_scan_flagged")
	if err != nil {
		if errors.Is(err, bbs.ErrUnsupportedOperation) {
			slog.Debug("bbs skipping media scan abone on non-moderatable provider post", "post_id", pm.PostID)
			return
		}
		slog.Warn("bbs failed to execute media scan abone", "post_id", pm.PostID, "err", err)
		return
	}
	if aboned != nil && thread != nil {
		if syncErr := s.SyncAbone(ctx, client, *aboned, *thread); syncErr != nil {
			slog.Warn("bbs failed to sync flagged media abone", "post_id", aboned.ID, "err", syncErr)
		}
	}
}

// HandleChannelDelete deactivates board mounts when a Discord channel is manually deleted (prevents 404 loops).
func (s *Syncer) HandleChannelDelete(ctx context.Context, channelID snowflake.ID) {
	mount, err := s.Service.Store.GetBoardMountByChannel(ctx, channelID)
	if err != nil {
		return
	}
	_ = s.Service.Store.DeactivateBoardMount(ctx, mount.ID)
}

// HandleThreadDelete cleans up thread mirror metadata when a Discord thread is manually deleted.
func (s *Syncer) HandleThreadDelete(ctx context.Context, threadID snowflake.ID) {
	mirror, err := s.Service.Store.GetThreadMirrorByDiscordThread(ctx, threadID)
	if err != nil {
		return
	}
	_ = s.Service.Store.DeleteThreadMirror(ctx, mirror.ID)
}

// RefreshBoardGuide serializes board guide edits against repositionBoardTextGuide under the channel mutex
// and reloads the latest board rules and guide message/post IDs before updating Discord.
func (s *Syncer) RefreshBoardGuide(ctx context.Context, client *bot.Client, guildID snowflake.ID, boardID uuid.UUID, fallbackLocale discord.Locale) {
	s.refreshBoardGuide(ctx, client, guildID, boardID, fallbackLocale, nil)
}

func (s *Syncer) refreshBoardGuide(ctx context.Context, client *bot.Client, guildID snowflake.ID, boardID uuid.UUID, fallbackLocale discord.Locale, preloaded *bbs.Board) {
	if client == nil {
		return
	}
	mount, err := s.Service.Store.GetBoardMountByGuildAndBoard(ctx, guildID, boardID)
	if err != nil || !mount.Active {
		return
	}
	s.channelGuideLocks.Lock(mount.ChannelID)
	defer s.channelGuideLocks.Unlock(mount.ChannelID)

	latestMount, err := s.Service.Store.GetBoardMount(ctx, mount.ID)
	if err != nil || !latestMount.Active {
		return
	}
	var latestBoard *bbs.Board
	if preloaded != nil && (latestMount.ProviderKey == "" || preloaded.ProviderKey == latestMount.ProviderKey) {
		latestBoard = preloaded
	} else {
		latestBoard, err = s.Service.GetBoardByProvider(ctx, latestMount.ProviderKey, boardID)
		if err != nil {
			return
		}
	}
	mLoc := s.resolveMountLocaleWithFallback(ctx, client, *latestMount, fallbackLocale)
	if latestMount.Locale != string(mLoc) {
		latestMount.Locale = string(mLoc)
		if uErr := s.Service.Store.UpdateBoardMount(ctx, latestMount); uErr != nil {
			slog.Warn("bbs failed to sync mount locale", "mount_id", latestMount.ID, "err", uErr)
		}
	}
	guide := RenderBoardGuideWithOptions(*latestBoard, latestMount.ID, s.boardGuideOptions(*latestBoard), mLoc)
	mu := discord.MessageUpdate{
		Components:      &guide.Components,
		Flags:           &guide.Flags,
		AllowedMentions: guide.AllowedMentions,
	}
	if err := s.Validator.ValidateMessageUpdate(mu, true); err != nil {
		slog.Warn("bbs refreshLocalMountGuide validation failed", "mount_id", latestMount.ID, "err", err)
		return
	}
	if latestMount.PinnedPostID != nil {
		if err := WithUnarchiveRetry(client, *latestMount.PinnedPostID, func() error {
			_, editErr := client.Rest.UpdateMessage(*latestMount.PinnedPostID, *latestMount.PinnedPostID, mu)
			return editErr
		}); err != nil {
			slog.Warn("bbs failed to refresh forum pinned guide", "mount_id", latestMount.ID, "post_id", *latestMount.PinnedPostID, "err", err)
		}
		return
	}
	if latestMount.ControlMessageID != nil {
		if _, err := client.Rest.UpdateMessage(latestMount.ChannelID, *latestMount.ControlMessageID, mu); err != nil {
			slog.Warn("bbs failed to refresh text control guide", "mount_id", latestMount.ID, "msg_id", *latestMount.ControlMessageID, "err", err)
		}
	}
}

func (s *Syncer) repositionBoardTextGuide(ctx context.Context, client *bot.Client, mount bbs.BoardMount, board bbs.Board, locale discord.Locale) {
	if client == nil || s.Guard.IsThrottled(time.Now()) {
		return
	}
	s.channelGuideLocks.Lock(mount.ChannelID)
	defer s.channelGuideLocks.Unlock(mount.ChannelID)

	latestMount, err := s.Service.Store.GetBoardMount(ctx, mount.ID)
	if err != nil || !latestMount.Active {
		return
	}
	latestBoard := board
	if freshBoard, bErr := s.Service.GetBoard(ctx, board.ID); bErr == nil && freshBoard != nil {
		latestBoard = *freshBoard
	}
	guideMsg := RenderBoardGuideWithOptions(latestBoard, latestMount.ID, s.boardGuideOptions(latestBoard), locale)
	if err := s.Validator.ValidateMessageCreate(guideMsg); err != nil {
		return
	}
	oldControlID := latestMount.ControlMessageID
	sent, err := client.Rest.CreateMessage(latestMount.ChannelID, guideMsg)
	if err != nil {
		s.Guard.RecordError(uuid.Nil, err, time.Now())
		return
	}
	updated, dbErr := s.Service.Store.UpdateBoardMountControl(ctx, latestMount.ID, &sent.ID)
	if dbErr != nil || !updated {
		_ = client.Rest.DeleteMessage(latestMount.ChannelID, sent.ID)
		return
	}
	if oldControlID != nil && *oldControlID != sent.ID {
		if delErr := client.Rest.DeleteMessage(latestMount.ChannelID, *oldControlID); delErr != nil {
			s.Guard.RecordError(uuid.Nil, delErr, time.Now())
		}
	}
}

type mirroredPostRef struct {
	threadID snowflake.ID
	msgID    snowflake.ID
}

func (s *Syncer) notifyWatchers(
	ctx context.Context,
	client *bot.Client,
	board bbs.Board,
	thread bbs.Thread,
	post bbs.Post,
	mirroredByGuild map[snowflake.ID]mirroredPostRef,
) {
	if client == nil {
		return
	}
	watches, err := s.Service.Store.ListThreadWatches(ctx, thread.ID)
	if err != nil || len(watches) == 0 {
		return
	}
	var authorUserID snowflake.ID
	if audit, err := s.Service.Store.GetAuditPostInfo(ctx, post.ID); err == nil && audit != nil {
		authorUserID = audit.AuthorUserID
	} else if err != nil && !errors.Is(err, bbs.ErrNotFound) {
		return
	}

	// Access GORM DB from native store via database helper if available, or check user DM via DB if attached.
	now := time.Now()
	for _, w := range watches {
		if authorUserID != 0 && w.UserID == authorUserID {
			continue
		}
		if _, cErr := s.Service.CheckConsent(ctx, w.UserID); cErr != nil {
			if errors.Is(cErr, bbs.ErrConsentRequired) {
				_ = s.Service.Store.DeleteThreadWatch(ctx, thread.ID, w.UserID)
			}
			continue
		}
		if s.CanSendDM != nil && !s.CanSendDM(ctx, w.UserID) {
			continue
		}
		if !s.DMCache.AllowNotify(thread.ID, w.UserID, now) {
			continue
		}
		dmChID, err := s.DMCache.GetOrCreateDMChannel(client, w.UserID)
		if err != nil {
			if IsJSONError(err, JSONErrCannotDMUser) {
				_ = s.Service.Store.DeleteThreadWatch(ctx, thread.ID, w.UserID)
			}
			continue
		}
		watchLocale := discord.LocaleJapanese
		if w.Locale != "" {
			watchLocale = discord.Locale(w.Locale)
		} else if s.UserLocale != nil {
			watchLocale = s.UserLocale(ctx, w.UserID)
		}
		dmTitle := i18n.TranslateText(watchLocale, "components.bbs.watch.dm.title")
		bodyText := i18n.TranslateText(watchLocale, "components.bbs.watch.dm.body", map[string]any{
			"board":  bbs.ClearFormat(board.Name),
			"thread": bbs.ClearFormat(thread.Title),
			"res":    post.ResNumber,
		})
		if w.GuildID != 0 {
			if ref, ok := mirroredByGuild[w.GuildID]; ok && ref.threadID != 0 && ref.msgID != 0 {
				bodyText += "\n" + discord.MessageURL(w.GuildID, ref.threadID, ref.msgID)
			}
		}
		unwatchBtn := TruncateRunes(i18n.TranslateText(watchLocale, "components.bbs.watch.dm.unwatch_btn"), MaxButtonLabelRunes)
		dmMsg := discord.NewMessageCreateV2(
			discord.NewContainer(
				discord.NewSection(
					discord.NewTextDisplay(dmTitle),
					discord.NewTextDisplay(TruncateRunes(bodyText, 1000)),
				).WithAccessory(discord.NewDangerButton(unwatchBtn, fmt.Sprintf("/bbs/watch/toggle/%s", thread.ID))),
			).WithAccentColor(ColorNotice),
		).WithAllowedMentions(&discord.AllowedMentions{})
		if vErr := s.Validator.ValidateMessageCreate(dmMsg); vErr != nil {
			continue
		}
		if _, err := client.Rest.CreateMessage(dmChID, dmMsg); err != nil {
			if IsJSONError(err, JSONErrCannotDMUser) {
				s.DMCache.Invalidate(w.UserID)
				_ = s.Service.Store.DeleteThreadWatch(ctx, thread.ID, w.UserID)
			}
		}
	}
}

// CanSendDMToUser checks the user's DMEnabled flag in gobot's core user table.
func CanSendDMToUser(ctx context.Context, gdb *database.DB, userID snowflake.ID) bool {
	if gdb == nil || gdb.DB == nil {
		return true
	}
	u, err := database.GetOrCreateUser(gdb.DB.WithContext(ctx), userID)
	if err != nil {
		slog.Warn("bbs failed to load user DM preference; suppressing DM notification", "user_id", userID, "err", err)
		return false
	}
	return u.DMEnabled
}

func (s *Syncer) guildURLResolver(ctx context.Context, threadID uuid.UUID, guildID snowflake.ID, discordThreadID snowflake.ID, preload ...uint32) func(resNum uint32) (string, bool) {
	var mu sync.Mutex
	cache := make(map[uint32]string, len(preload))
	missed := make(map[uint32]bool)
	if len(preload) > 0 {
		if mirrors, err := s.Service.Store.ListPostMirrorsByResNumbersAndGuild(ctx, threadID, preload, guildID); err == nil {
			for _, resNum := range preload {
				if resNum == 0 {
					continue
				}
				if pm, ok := mirrors[resNum]; ok && pm.DiscordMessageID != 0 {
					cache[resNum] = discord.MessageURL(guildID, discordThreadID, pm.DiscordMessageID)
				} else {
					missed[resNum] = true
				}
			}
		}
	}
	return func(resNum uint32) (string, bool) {
		mu.Lock()
		if u, ok := cache[resNum]; ok {
			mu.Unlock()
			return u, true
		}
		if missed[resNum] {
			mu.Unlock()
			return "", false
		}
		mu.Unlock()

		pm, err := s.Service.Store.GetPostMirrorByResAndGuild(ctx, threadID, resNum, guildID)
		if err != nil || pm.DiscordMessageID == 0 {
			mu.Lock()
			missed[resNum] = true
			mu.Unlock()
			return "", false
		}
		u := discord.MessageURL(guildID, discordThreadID, pm.DiscordMessageID)
		mu.Lock()
		cache[resNum] = u
		mu.Unlock()
		return u, true
	}
}

func (s *Syncer) handleMountRESTError(ctx context.Context, mountID uuid.UUID, probeSeq uint64, err error) {
	if s.Guard.RecordMountError(mountID, probeSeq, err, time.Now()) {
		slog.Warn("bbs deactivating mount after 404", "mount_id", mountID, "err", err)
		_ = s.Service.Store.DeactivateBoardMount(ctx, mountID)
	}
}

func (s *Syncer) fanout(mounts []bbs.BoardMount, fn func(bbs.BoardMount)) {
	sem := make(chan struct{}, MaxFanoutConcurrency)
	var wg sync.WaitGroup
	for _, m := range mounts {
		wg.Add(1)
		go func(mount bbs.BoardMount) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			fn(mount)
		}(m)
	}
	wg.Wait()
}

func (s *Syncer) backgroundCtx() context.Context {
	return context.Background()
}
