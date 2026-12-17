package message

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/uuidv7"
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func setupMessageHotpathEnv(tb testing.TB, recordSQL bool, guildID, channelID snowflake.ID) (*components.Components, *gorm.DB, *sqlCounterLogger, *bot.Client, *[]capturedRequest, *sync.Mutex) {
	tb.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		tb.Fatalf("failed to load locales: %v", err)
	}

	counter := &sqlCounterLogger{recordSQL: recordSQL}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		tb.Fatalf("failed to open sqlite db: %v", err)
	}
	for _, model := range []any{
		&models.Guild{},
		&models.User{},
		&models.Member{},
		&models.WordSuffix{},
		&models.MessagePin{},
		&models.MessageRemind{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			tb.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild", Locale: discord.LocaleJapanese}).Error; err != nil {
		tb.Fatalf("seed guild: %v", err)
	}

	var mu sync.Mutex
	var reqs []capturedRequest
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		reqs = append(reqs, capturedRequest{Method: req.Method, Path: req.URL.Path, Body: body})
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"999999","channel_id":"%d","content":"ok"}`, channelID))),
		}, nil
	})
	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	var ch discord.GuildTextChannel
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%d","type":0,"guild_id":"%d","name":"general"}`, channelID, guildID)), &ch); err != nil {
		tb.Fatalf("unmarshal channel: %v", err)
	}
	caches.AddChannel(ch)
	client := &bot.Client{
		ApplicationID: snowflake.ID(100),
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(&http.Client{Transport: rt}))),
		Caches:        caches,
	}

	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	counter.Reset()
	return comp, gdb, counter, client, &reqs, &mu
}

func TestMessageEventHandler_GuildMessageCreate_SuffixPathExecutesOneQuery(t *testing.T) {
	guildID := snowflake.ID(91001)
	channelID := snowflake.ID(91002)
	userID := snowflake.ID(91003)

	comp, gdb, counter, client, _, _ := setupMessageHotpathEnv(t, true, guildID, channelID)
	if err := gdb.Create(&models.User{ID: userID, Name: "tester", Locale: discord.LocaleJapanese}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}

	cmd := buildCommand()
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "plain_text", content: "hello world without emoji"},
		{name: "with_emoji", content: "hello world 🎉"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := &events.GuildMessageCreate{
				GenericGuildMessage: &events.GenericGuildMessage{
					GenericEvent: events.NewGenericEvent(client, 0, 0),
					GuildID:      guildID,
					ChannelID:    channelID,
					MessageID:    snowflake.ID(91004),
					Message: discord.Message{
						ID:        snowflake.ID(91004),
						ChannelID: channelID,
						Type:      discord.MessageTypeDefault,
						Content:   tc.content,
						Author: discord.User{
							ID:       userID,
							Username: "tester",
						},
					},
				},
			}

			counter.Reset()
			if err := cmd.EventHandler(comp, ev); err != nil {
				t.Fatalf("OnEvent failed: %v", err)
			}

			queries := counter.Snapshot()
			var userQueries, suffixQueries int
			for _, q := range queries {
				if strings.Contains(q, "`users`") {
					userQueries++
				}
				if strings.Contains(q, "`word_suffixes`") {
					suffixQueries++
				}
			}
			if userQueries != 0 {
				t.Errorf("executed %d users query(s), want 0; queries: %v", userQueries, queries)
			}
			if suffixQueries != 1 {
				t.Errorf("executed %d word_suffixes query(s), want 1; queries: %v", suffixQueries, queries)
			}
		})
	}
}

func TestMessageEventHandler_WordSuffix_GuildOverridesGlobal(t *testing.T) {
	guildID := snowflake.ID(92001)
	channelID := snowflake.ID(92002)
	userID := snowflake.ID(92003)

	for _, tc := range []struct {
		name        string
		seedGlobal  bool
		seedGuild   bool
		globalFirst bool
		wantSuffix  string
	}{
		{
			name:        "guild_overrides_global_inserted_global_first",
			seedGlobal:  true,
			seedGuild:   true,
			globalFirst: true,
			wantSuffix:  "guild_nya",
		},
		{
			name:        "guild_overrides_global_inserted_guild_first",
			seedGlobal:  true,
			seedGuild:   true,
			globalFirst: false,
			wantSuffix:  "guild_nya",
		},
		{
			name:       "global_fallback_when_no_guild_suffix",
			seedGlobal: true,
			seedGuild:  false,
			wantSuffix: "global_wan",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comp, gdb, counter, client, reqs, mu := setupMessageHotpathEnv(t, true, guildID, channelID)
			if err := gdb.Create(&models.User{ID: userID, Name: "tester", Locale: discord.LocaleEnglishUS}).Error; err != nil {
				t.Fatalf("seed user: %v", err)
			}

			globalRow := models.WordSuffix{
				ID:      uuidv7.New(),
				GuildID: nil,
				OwnerID: userID,
				Suffix:  "global_wan",
				Rule:    WordSuffixRuleWarn,
			}
			guildRow := models.WordSuffix{
				ID:      uuidv7.New(),
				GuildID: &guildID,
				OwnerID: userID,
				Suffix:  "guild_nya",
				Rule:    WordSuffixRuleWarn,
			}

			if tc.globalFirst {
				if tc.seedGlobal {
					if err := gdb.Create(&globalRow).Error; err != nil {
						t.Fatalf("seed global suffix: %v", err)
					}
				}
				if tc.seedGuild {
					if err := gdb.Create(&guildRow).Error; err != nil {
						t.Fatalf("seed guild suffix: %v", err)
					}
				}
			} else {
				if tc.seedGuild {
					if err := gdb.Create(&guildRow).Error; err != nil {
						t.Fatalf("seed guild suffix: %v", err)
					}
				}
				if tc.seedGlobal {
					if err := gdb.Create(&globalRow).Error; err != nil {
						t.Fatalf("seed global suffix: %v", err)
					}
				}
			}

			cmd := buildCommand()
			ev := &events.GuildMessageCreate{
				GenericGuildMessage: &events.GenericGuildMessage{
					GenericEvent: events.NewGenericEvent(client, 0, 0),
					GuildID:      guildID,
					ChannelID:    channelID,
					MessageID:    snowflake.ID(92004),
					Message: discord.Message{
						ID:        snowflake.ID(92004),
						ChannelID: channelID,
						Type:      discord.MessageTypeDefault,
						Content:   "hello without suffix",
						Author: discord.User{
							ID:       userID,
							Username: "tester",
						},
					},
				},
			}

			counter.Reset()
			if err := cmd.EventHandler(comp, ev); err != nil {
				t.Fatalf("OnEvent failed: %v", err)
			}

			var suffixQueries int
			for _, q := range counter.Snapshot() {
				if strings.Contains(q, "`word_suffixes`") {
					suffixQueries++
				}
			}
			if suffixQueries != 1 {
				t.Errorf("executed %d word_suffixes query(s), want 1", suffixQueries)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(*reqs) == 0 {
				t.Fatalf("expected warning message REST call, got none")
			}
			var payload map[string]any
			if err := json.Unmarshal((*reqs)[len(*reqs)-1].Body, &payload); err != nil {
				t.Fatalf("unmarshal warning payload: %v", err)
			}
			content, _ := payload["content"].(string)
			wantLine1 := i18n.TranslateText(discord.LocaleEnglishUS, "components.message.suffix.warn.message.1", nil)
			wantLine2 := i18n.TranslateText(discord.LocaleEnglishUS, "components.message.suffix.warn.message.2", map[string]any{"suffix": tc.wantSuffix})
			if !strings.Contains(content, wantLine1) || !strings.Contains(content, wantLine2) {
				t.Errorf("warning content = %q, want localized en-US warning for suffix %q (%q / %q)", content, tc.wantSuffix, wantLine1, wantLine2)
			}
		})
	}
}

func TestMessageEventHandler_WordSuffix_WarnSkipsUserQueryWhenSuffixMatches(t *testing.T) {
	guildID := snowflake.ID(93001)
	channelID := snowflake.ID(93002)
	userID := snowflake.ID(93003)

	comp, gdb, counter, client, reqs, mu := setupMessageHotpathEnv(t, true, guildID, channelID)
	if err := gdb.Create(&models.User{ID: userID, Name: "tester", Locale: discord.LocaleEnglishUS}).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := gdb.Create(&models.WordSuffix{
		ID:      uuidv7.New(),
		GuildID: &guildID,
		OwnerID: userID,
		Suffix:  "nya",
		Rule:    WordSuffixRuleWarn,
	}).Error; err != nil {
		t.Fatalf("seed suffix: %v", err)
	}

	cmd := buildCommand()
	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(93004),
			Message: discord.Message{
				ID:        snowflake.ID(93004),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello nya",
				Author: discord.User{
					ID:       userID,
					Username: "tester",
				},
			},
		},
	}

	counter.Reset()
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("OnEvent failed: %v", err)
	}

	for _, q := range counter.Snapshot() {
		if strings.Contains(q, "`users`") {
			t.Errorf("unexpected users query when suffix already matches: %s", q)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*reqs) != 0 {
		t.Errorf("expected 0 REST calls when suffix matches, got %d", len(*reqs))
	}
}

func BenchmarkMessageEventHandler(b *testing.B) {
	guildID := snowflake.ID(94001)
	channelID := snowflake.ID(94002)
	userID := snowflake.ID(94003)

	comp, gdb, counter, client, _, _ := setupMessageHotpathEnv(b, false, guildID, channelID)
	if err := gdb.Create(&models.User{ID: userID, Name: "bench", Locale: discord.LocaleJapanese}).Error; err != nil {
		b.Fatalf("seed user: %v", err)
	}

	cmd := buildCommand()
	plainEvent := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(94004),
			Message: discord.Message{
				ID:        snowflake.ID(94004),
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
			MessageID:    snowflake.ID(94005),
			Message: discord.Message{
				ID:        snowflake.ID(94005),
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

	b.Run("GuildMessageCreate_PlainText", func(b *testing.B) {
		counter.Reset()
		b.ResetTimer()
		for range b.N {
			if err := cmd.EventHandler(comp, plainEvent); err != nil {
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
			if err := cmd.EventHandler(comp, emojiEvent); err != nil {
				b.Fatalf("OnEvent failed: %v", err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(counter.Count())/float64(b.N), "queries/op")
	})
}
