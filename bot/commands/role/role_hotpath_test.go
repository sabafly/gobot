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
 *
 */

package role

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

type sqlCounterLogger struct {
	recordSQL bool
	count     atomic.Int64
	mu        sync.Mutex
	queries   []string
}

func (l *sqlCounterLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *sqlCounterLogger) Info(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Warn(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Error(context.Context, string, ...any)    {}
func (l *sqlCounterLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	l.count.Add(1)
	if !l.recordSQL {
		return
	}
	sql, _ := fc()
	l.mu.Lock()
	l.queries = append(l.queries, sql)
	l.mu.Unlock()
}

func (l *sqlCounterLogger) Reset() {
	l.count.Store(0)
	if !l.recordSQL {
		return
	}
	l.mu.Lock()
	l.queries = l.queries[:0]
	l.mu.Unlock()
}

func (l *sqlCounterLogger) Count() int64 {
	return l.count.Load()
}

func (l *sqlCounterLogger) Snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.queries))
	copy(out, l.queries)
	return out
}

func setupRoleSQLCounterDB(tb testing.TB, recordSQL bool) (*components.Components, *gorm.DB, *sqlCounterLogger) {
	tb.Helper()
	counter := &sqlCounterLogger{recordSQL: recordSQL}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		tb.Fatalf("failed to open sqlite DB: %v", err)
	}
	for _, model := range []any{
		&models.User{},
		&models.Guild{},
		&models.Member{},
		&models.RolePanel{},
		&models.RolePanelEdit{},
		&models.RolePanelPlaced{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			tb.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	counter.Reset()
	return c, gdb, counter
}

func TestRoleEventHandler_GuildMessageCreate_PlainTextExecutesZeroQueries(t *testing.T) {
	c, gdb, counter := setupRoleSQLCounterDB(t, true)
	guildID := snowflake.ID(81001)
	channelID := snowflake.ID(81002)
	userID := snowflake.ID(81003)

	if err := gdb.Create(&models.User{ID: userID, Name: "tester", Locale: discord.LocaleJapanese}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild"}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}

	client := newRoleTestClient(snowflake.ID(81000), nil)
	cmd := buildCommand()
	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(81004),
			Message: discord.Message{
				ID:        snowflake.ID(81004),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello world without any emoji",
				Author: discord.User{
					ID:       userID,
					Username: "tester",
				},
			},
		},
	}

	counter.Reset()
	if err := cmd.EventHandler(c, ev); err != nil {
		t.Fatalf("OnEvent failed: %v", err)
	}

	got := counter.Snapshot()
	if len(got) != 0 {
		t.Errorf("plain-text GuildMessageCreate executed %d SQL query(s), want 0:\n%v", len(got), got)
	}
}

func TestRoleEventHandler_GuildMessageCreate_EmojiNoEditExecutesOneQuery(t *testing.T) {
	c, gdb, counter := setupRoleSQLCounterDB(t, true)
	guildID := snowflake.ID(82001)
	channelID := snowflake.ID(82002)
	userID := snowflake.ID(82003)
	otherUserID := snowflake.ID(82004)
	tok := "other-token"

	if err := gdb.Create(&models.User{ID: userID, Name: "tester", Locale: discord.LocaleJapanese}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild"}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}
	panel := models.RolePanel{ID: uuid.New(), Name: "Panel", GuildID: guildID}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("seed panel: %v", err)
	}
	// Another user's active edit in the same channel should be filtered out in SQL.
	if err := gdb.Create(&models.RolePanelEdit{
		ID:          uuid.New(),
		ChannelID:   channelID,
		EmojiAuthor: &otherUserID,
		Token:       &tok,
		GuildID:     guildID,
		ParentID:    panel.ID,
	}).Error; err != nil {
		t.Fatalf("seed other user edit: %v", err)
	}

	client := newRoleTestClient(snowflake.ID(82000), nil)
	cmd := buildCommand()
	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(82005),
			Message: discord.Message{
				ID:        snowflake.ID(82005),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello 🎉",
				Author: discord.User{
					ID:       userID,
					Username: "tester",
				},
			},
		},
	}

	counter.Reset()
	if err := cmd.EventHandler(c, ev); err != nil {
		t.Fatalf("OnEvent failed: %v", err)
	}

	got := counter.Snapshot()
	if len(got) != 1 {
		t.Errorf("emoji GuildMessageCreate without matching edit executed %d SQL query(s), want 1:\n%v", len(got), got)
	}
	for _, q := range got {
		if strings.Contains(q, "`users`") {
			t.Errorf("unexpected users query: %s", q)
		}
	}
}

func TestRoleEventHandler_GuildMessageCreate_ActiveEditUpdatesPanelAndClearsState(t *testing.T) {
	loadTestLocales(t)
	c, gdb, _ := setupRoleSQLCounterDB(t, true)

	guildID := snowflake.ID(83001)
	channelID := snowflake.ID(83002)
	userID := snowflake.ID(83003)
	roleID := snowflake.ID(83004)
	botID := snowflake.ID(83000)
	tok := "edit-interaction-token"

	if err := gdb.Create(&models.User{ID: userID, Name: "mod", Locale: discord.LocaleEnglishUS}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild"}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}
	panel := models.RolePanel{
		ID:      uuid.New(),
		Name:    "Test Panel",
		GuildID: guildID,
		Roles:   []models.Role{{ID: roleID, Name: "Member"}},
	}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("seed panel: %v", err)
	}
	edit := models.RolePanelEdit{
		ID:           uuid.New(),
		ChannelID:    channelID,
		EmojiAuthor:  &userID,
		Token:        &tok,
		SelectedRole: &roleID,
		Roles:        []models.Role{{ID: roleID, Name: "Member"}},
		GuildID:      guildID,
		ParentID:     panel.ID,
	}
	if err := gdb.Create(&edit).Error; err != nil {
		t.Fatalf("seed edit: %v", err)
	}

	type restReq struct {
		method string
		path   string
		body   string
	}
	var mu sync.Mutex
	var reqs []restReq
	client := newRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		reqs = append(reqs, restReq{method: req.Method, path: req.URL.Path, body: string(b)})
		mu.Unlock()
		return jsonResponse(http.StatusOK, `{}`), nil
	}))
	client.Caches.AddRole(discord.Role{ID: roleID, GuildID: guildID, Name: "Member"})

	cmd := buildCommand()
	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(83005),
			Message: discord.Message{
				ID:        snowflake.ID(83005),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "🔥",
				Author: discord.User{
					ID:       userID,
					Username: "mod",
				},
			},
		},
	}

	if err := cmd.EventHandler(c, ev); err != nil {
		t.Fatalf("OnEvent failed: %v", err)
	}

	var updated models.RolePanelEdit
	if err := gdb.Where("id = ?", edit.ID).First(&updated).Error; err != nil {
		t.Fatalf("reload edit: %v", err)
	}
	if updated.EmojiAuthor != nil {
		t.Errorf("expected EmojiAuthor to be nil, got %v", *updated.EmojiAuthor)
	}
	if updated.Token != nil {
		t.Errorf("expected Token to be nil, got %q", *updated.Token)
	}
	if !updated.Modified {
		t.Errorf("expected Modified to be true")
	}
	if len(updated.Roles) != 1 || updated.Roles[0].Emoji == nil || updated.Roles[0].Emoji.Name != "🔥" {
		t.Errorf("expected role emoji to be 🔥, got %+v", updated.Roles)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawReaction, sawUpdate bool
	for _, r := range reqs {
		if r.method == http.MethodPut && strings.Contains(r.path, "/reactions/") {
			sawReaction = true
		}
		if r.method == http.MethodPatch && strings.Contains(r.path, "/webhooks/") && strings.Contains(r.path, tok) {
			sawUpdate = true
		}
	}
	if !sawReaction {
		t.Errorf("expected checkmark reaction REST call, got requests: %+v", reqs)
	}
	if !sawUpdate {
		t.Errorf("expected interaction response update REST call, got requests: %+v", reqs)
	}
}

func TestRoleEventHandler_GuildMessageReactionAdd_NonPanelExecutesOneQuery(t *testing.T) {
	c, gdb, counter := setupRoleSQLCounterDB(t, true)
	guildID := snowflake.ID(84001)
	channelID := snowflake.ID(84002)
	messageID := snowflake.ID(84003)
	userID := snowflake.ID(84004)

	if err := gdb.Create(&models.User{ID: userID, Name: "reactor", Locale: discord.LocaleJapanese}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}

	client := newRoleTestClient(snowflake.ID(84000), nil)
	cmd := buildCommand()
	ev := &events.GuildMessageReactionAdd{
		GenericGuildMessageReaction: &events.GenericGuildMessageReaction{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			UserID:       userID,
			ChannelID:    channelID,
			MessageID:    messageID,
			GuildID:      guildID,
			Emoji:        discord.PartialEmoji{Name: new("👍")},
		},
		Member: discord.Member{
			User: discord.User{
				ID:       userID,
				Username: "reactor",
			},
		},
	}

	counter.Reset()
	if err := cmd.EventHandler(c, ev); err != nil {
		t.Fatalf("OnEvent failed: %v", err)
	}

	got := counter.Snapshot()
	if len(got) != 1 {
		t.Errorf("non-panel GuildMessageReactionAdd executed %d SQL query(s), want 1:\n%v", len(got), got)
	}
	for _, q := range got {
		if strings.Contains(q, "`users`") {
			t.Errorf("unexpected users query on non-panel reaction: %s", q)
		}
	}
}

func TestRoleEventHandler_GuildMessageReactionAdd_PanelHideNoticeAndNotice(t *testing.T) {
	loadTestLocales(t)

	for _, tc := range []struct {
		name           string
		hideNotice     bool
		wantUsersQuery bool
		wantNotice     bool
	}{
		{
			name:           "hide_notice_skips_user_query",
			hideNotice:     true,
			wantUsersQuery: false,
			wantNotice:     false,
		},
		{
			name:           "show_notice_uses_user_locale",
			hideNotice:     false,
			wantUsersQuery: true,
			wantNotice:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, gdb, counter := setupRoleSQLCounterDB(t, true)
			guildID := snowflake.ID(85001)
			channelID := snowflake.ID(85002)
			messageID := snowflake.ID(85003)
			userID := snowflake.ID(85004)
			roleID := snowflake.ID(85005)
			botID := snowflake.ID(85000)

			if err := gdb.Create(&models.User{ID: userID, Name: "reactor", Locale: discord.LocaleEnglishUS}).Error; err != nil {
				t.Fatalf("seed user: %v", err)
			}
			panel := models.RolePanel{ID: uuid.New(), Name: "Panel", GuildID: guildID}
			if err := gdb.Create(&panel).Error; err != nil {
				t.Fatalf("seed panel: %v", err)
			}
			place := models.RolePanelPlaced{
				ID:          uuid.New(),
				GuildID:     guildID,
				ChannelID:   channelID,
				MessageID:   &messageID,
				RolePanelID: panel.ID,
				Type:        "reaction",
				HideNotice:  tc.hideNotice,
				Name:        "Panel",
				Roles:       []models.Role{{ID: roleID, Name: "Member", Emoji: &discord.ComponentEmoji{Name: "👍"}}},
			}
			if err := gdb.Create(&place).Error; err != nil {
				t.Fatalf("seed place: %v", err)
			}

			var mu sync.Mutex
			var noticeBodies []string
			client := newRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(req.Body)
				if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages") {
					mu.Lock()
					noticeBodies = append(noticeBodies, string(b))
					mu.Unlock()
					return jsonResponse(http.StatusOK, `{"id":"85999","channel_id":"85002"}`), nil
				}
				return jsonResponse(http.StatusNoContent, ``), nil
			}))
			client.Caches.AddRole(discord.Role{ID: roleID, GuildID: guildID, Name: "Member"})

			cmd := buildCommand()
			ev := &events.GuildMessageReactionAdd{
				GenericGuildMessageReaction: &events.GenericGuildMessageReaction{
					GenericEvent: events.NewGenericEvent(client, 0, 0),
					UserID:       userID,
					ChannelID:    channelID,
					MessageID:    messageID,
					GuildID:      guildID,
					Emoji:        discord.PartialEmoji{Name: new("👍")},
				},
				Member: discord.Member{
					User: discord.User{
						ID:       userID,
						Username: "reactor",
					},
				},
			}

			counter.Reset()
			if err := cmd.EventHandler(c, ev); err != nil {
				t.Fatalf("OnEvent failed: %v", err)
			}

			var sawUsersQuery bool
			for _, q := range counter.Snapshot() {
				if strings.Contains(q, "`users`") {
					sawUsersQuery = true
				}
			}
			if sawUsersQuery != tc.wantUsersQuery {
				t.Errorf("users query executed = %v, want %v; queries: %v", sawUsersQuery, tc.wantUsersQuery, counter.Snapshot())
			}

			mu.Lock()
			defer mu.Unlock()
			if tc.wantNotice {
				if len(noticeBodies) != 1 {
					t.Fatalf("expected 1 notice message, got %d", len(noticeBodies))
				}
				wantTitle := i18n.TranslateText(discord.LocaleEnglishUS, "components.role.panel.use.added", nil)
				if !strings.Contains(noticeBodies[0], wantTitle) {
					t.Errorf("expected notice body to contain en-US title %q, got %s", wantTitle, noticeBodies[0])
				}
			} else if len(noticeBodies) != 0 {
				t.Errorf("expected 0 notice messages, got %d: %v", len(noticeBodies), noticeBodies)
			}
		})
	}
}

func BenchmarkRoleEventHandler(b *testing.B) {
	c, gdb, counter := setupRoleSQLCounterDB(b, false)
	guildID := snowflake.ID(86001)
	channelID := snowflake.ID(86002)
	messageID := snowflake.ID(86003)
	userID := snowflake.ID(86004)

	if err := gdb.Create(&models.User{ID: userID, Name: "bench", Locale: discord.LocaleJapanese}).Error; err != nil {
		b.Fatalf("seed user: %v", err)
	}
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "BenchGuild"}).Error; err != nil {
		b.Fatalf("seed guild: %v", err)
	}

	client := newRoleTestClient(snowflake.ID(86000), nil)
	cmd := buildCommand()

	plainEvent := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    messageID,
			Message: discord.Message{
				ID:        messageID,
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello world without emojis",
				Author: discord.User{
					ID:       userID,
					Username: "bench",
				},
			},
		},
	}

	emojiEvent := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    messageID,
			Message: discord.Message{
				ID:        messageID,
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello world 🎉",
				Author: discord.User{
					ID:       userID,
					Username: "bench",
				},
			},
		},
	}

	reactionEvent := &events.GuildMessageReactionAdd{
		GenericGuildMessageReaction: &events.GenericGuildMessageReaction{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			UserID:       userID,
			ChannelID:    channelID,
			MessageID:    messageID,
			GuildID:      guildID,
			Emoji:        discord.PartialEmoji{Name: new("👍")},
		},
		Member: discord.Member{
			User: discord.User{
				ID:       userID,
				Username: "bench",
			},
		},
	}

	b.Run("GuildMessageCreate_PlainText", func(b *testing.B) {
		counter.Reset()
		b.ResetTimer()
		for range b.N {
			if err := cmd.EventHandler(c, plainEvent); err != nil {
				b.Fatalf("OnEvent failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(counter.Count())/float64(b.N), "queries/op")
	})

	b.Run("GuildMessageCreate_Emoji", func(b *testing.B) {
		counter.Reset()
		b.ResetTimer()
		for range b.N {
			if err := cmd.EventHandler(c, emojiEvent); err != nil {
				b.Fatalf("OnEvent failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(counter.Count())/float64(b.N), "queries/op")
	})

	b.Run("GuildMessageReactionAdd_NonPanel", func(b *testing.B) {
		counter.Reset()
		b.ResetTimer()
		for range b.N {
			if err := cmd.EventHandler(c, reactionEvent); err != nil {
				b.Fatalf("OnEvent failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(counter.Count())/float64(b.N), "queries/op")
	})
}
