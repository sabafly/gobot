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
	"github.com/sabafly/gobot/internal/discordutil"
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

func setupPinnedHotpathEnv(t *testing.T, appID, guildID, channelID, webhookID snowflake.ID, dbLocale discord.Locale) (*components.Components, *gorm.DB, *sqlCounterLogger, *bot.Client, *[]capturedRequest, *sync.Mutex) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("failed to load locales: %v", err)
	}
	t.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	counter := &sqlCounterLogger{recordSQL: true}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: counter})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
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
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "PinGuild", Locale: dbLocale}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}

	var mu sync.Mutex
	var reqs []capturedRequest
	var msgSeq atomic.Int64
	msgSeq.Store(990000)

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		reqs = append(reqs, capturedRequest{Method: req.Method, Path: req.URL.Path, Body: body})
		mu.Unlock()

		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, fmt.Sprintf("/channels/%d", channelID)):
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"%d","type":0,"guild_id":"%d","name":"general"}`, channelID, guildID))),
			}, nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, fmt.Sprintf("/channels/%d/webhooks", channelID)):
			whJSON := fmt.Sprintf(`[{"id":"%d","type":1,"channel_id":"%d","name":"gobot","token":"pin-tok","user":{"id":"%d","username":"gobot","discriminator":"0000","bot":true}}]`, webhookID, channelID, appID)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(whJSON)),
			}, nil
		case req.Method == http.MethodDelete && strings.Contains(req.URL.Path, fmt.Sprintf("/channels/%d/messages/", channelID)):
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/interactions/") && strings.HasSuffix(req.URL.Path, "/callback"):
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, fmt.Sprintf("/webhooks/%d/pin-tok", webhookID)):
			newID := msgSeq.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"%d","channel_id":"%d","content":"pinned"}`, newID, channelID))),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{}`)),
			}, nil
		}
	})

	caches := cache.New(cache.WithCaches(cache.FlagsAll))
	var ch discord.GuildTextChannel
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"id":"%d","type":0,"guild_id":"%d","name":"general"}`, channelID, guildID)), &ch); err != nil {
		t.Fatalf("unmarshal channel: %v", err)
	}
	caches.AddChannel(ch)

	client := &bot.Client{
		ApplicationID: appID,
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(&http.Client{Transport: rt}), rest.WithRateLimiter(rest.NewNoopRateLimiter()))),
		Caches:        caches,
	}
	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	counter.Reset()
	return comp, gdb, counter, client, &reqs, &mu
}

func TestMessageEventHandler_UnpinnedPlainText_ZeroPinAndGuildQueries(t *testing.T) {
	guildID := snowflake.ID(95001)
	channelID := snowflake.ID(95002)
	userID := snowflake.ID(95003)

	comp, _, counter, client, _, _ := setupMessageHotpathEnv(t, true, guildID, channelID)
	cmd := buildCommand()

	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(95004),
			Message: discord.Message{
				ID:        snowflake.ID(95004),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello plain text",
				Author:    discord.User{ID: userID, Username: "tester"},
			},
		},
	}

	// Warm negative pin presence cache.
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("warm-up OnEvent failed: %v", err)
	}

	counter.Reset()
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("second OnEvent failed: %v", err)
	}

	queries := counter.Snapshot()
	var guildQueries, pinQueries, suffixQueries int
	for _, q := range queries {
		if strings.Contains(q, "`guilds`") {
			guildQueries++
		}
		if strings.Contains(q, "`message_pins`") {
			pinQueries++
		}
		if strings.Contains(q, "`word_suffixes`") {
			suffixQueries++
		}
	}
	if guildQueries != 0 {
		t.Errorf("executed %d guilds query(s), want 0; queries: %v", guildQueries, queries)
	}
	if pinQueries != 0 {
		t.Errorf("executed %d message_pins query(s), want 0; queries: %v", pinQueries, queries)
	}
	if suffixQueries != 1 {
		t.Errorf("executed %d word_suffixes query(s), want 1; queries: %v", suffixQueries, queries)
	}
}

func TestMessageEventHandler_UnpinnedBot_ZeroQueries(t *testing.T) {
	guildID := snowflake.ID(95101)
	channelID := snowflake.ID(95102)

	comp, _, counter, client, _, _ := setupMessageHotpathEnv(t, true, guildID, channelID)
	cmd := buildCommand()

	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(95104),
			Message: discord.Message{
				ID:        snowflake.ID(95104),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "bot message",
				Author:    discord.User{ID: snowflake.ID(95103), Username: "other-bot", Bot: true},
			},
		},
	}

	// Warm negative pin presence cache.
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("warm-up OnEvent failed: %v", err)
	}

	counter.Reset()
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("second OnEvent failed: %v", err)
	}

	if got := counter.Count(); got != 0 {
		t.Errorf("unpinned bot message executed %d queries after warm-up, want 0; queries: %v", got, counter.Snapshot())
	}
}

func TestMessageEventHandler_PinnedSelfWebhook_ZeroQueries(t *testing.T) {
	const (
		appID     = snowflake.ID(95200)
		guildID   = snowflake.ID(95201)
		channelID = snowflake.ID(95202)
		webhookID = snowflake.ID(95203)
	)
	comp, gdb, counter, client, _, _ := setupPinnedHotpathEnv(t, appID, guildID, channelID, webhookID, discord.LocaleJapanese)
	if err := gdb.Create(&models.MessagePin{GuildID: guildID, ChannelID: channelID, Content: "sticky"}).Error; err != nil {
		t.Fatalf("seed pin: %v", err)
	}

	cmd := buildCommand()
	whID := webhookID
	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(95204),
			Message: discord.Message{
				ID:        snowflake.ID(95204),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "sticky",
				WebhookID: &whID,
				Author:    discord.User{ID: webhookID, Username: "gobot", Bot: true},
			},
		},
	}

	// Warm pin presence cache and webhook cache.
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("warm-up OnEvent failed: %v", err)
	}

	counter.Reset()
	if err := cmd.EventHandler(comp, ev); err != nil {
		t.Fatalf("second OnEvent failed: %v", err)
	}

	if got := counter.Count(); got != 0 {
		t.Errorf("pinned self-webhook message executed %d queries with warm caches, want 0; queries: %v", got, counter.Snapshot())
	}
}

func TestMessageEventHandler_PinnedRepost_LocaleCacheAndFallback(t *testing.T) {
	tests := []struct {
		name               string
		dbLocale           discord.Locale
		overrideLocale     discord.Locale
		discordPrefLocale  string
		wantGuildReads     int
		wantResolvedLocale discord.Locale
	}{
		{
			name:               "warm_guild_locale_override_zero_guild_reads",
			dbLocale:           discord.LocaleJapanese,
			overrideLocale:     discord.LocaleEnglishUS,
			discordPrefLocale:  "",
			wantGuildReads:     0,
			wantResolvedLocale: discord.LocaleEnglishUS,
		},
		{
			name:               "warm_discord_preferred_locale_zero_guild_reads",
			dbLocale:           discord.LocaleJapanese,
			overrideLocale:     "",
			discordPrefLocale:  "en-US",
			wantGuildReads:     0,
			wantResolvedLocale: discord.LocaleEnglishUS,
		},
		{
			name:               "db_guild_locale_fallback_when_both_empty",
			dbLocale:           discord.LocaleEnglishUS,
			overrideLocale:     "",
			discordPrefLocale:  "",
			wantGuildReads:     1,
			wantResolvedLocale: discord.LocaleEnglishUS,
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := snowflake.ID(95300 + i*10)
			appID := base
			guildID := base + 1
			channelID := base + 2
			webhookID := base + 3

			comp, gdb, counter, client, reqs, mu := setupPinnedHotpathEnv(t, appID, guildID, channelID, webhookID, tc.dbLocale)
			if err := gdb.Create(&models.MessagePin{GuildID: guildID, ChannelID: channelID, Content: "sticky"}).Error; err != nil {
				t.Fatalf("seed pin: %v", err)
			}

			if tc.overrideLocale != "" {
				if err := comp.SetGuildLocaleOverride(context.Background(), guildID, tc.overrideLocale); err != nil {
					t.Fatalf("SetGuildLocaleOverride: %v", err)
				}
			} else {
				// Warm guildLocaleCache with negative override entry.
				_ = comp.GuildLocaleOverride(context.Background(), guildID)
			}
			if tc.discordPrefLocale != "" {
				client.Caches.AddGuild(discord.CacheGuild{
					ID:              guildID,
					Name:            "PinGuild",
					PreferredLocale: tc.discordPrefLocale,
				})
			}

			// Warm pin presence cache.
			if hasPin, err := comp.HasMessagePin(context.Background(), guildID, channelID); err != nil || !hasPin {
				t.Fatalf("warm HasMessagePin = %v, %v; want true, nil", hasPin, err)
			}

			cmd := buildCommand()
			ev := &events.GuildMessageCreate{
				GenericGuildMessage: &events.GenericGuildMessage{
					GenericEvent: events.NewGenericEvent(client, 0, 0),
					GuildID:      guildID,
					ChannelID:    channelID,
					MessageID:    base + 4,
					Message: discord.Message{
						ID:        base + 4,
						ChannelID: channelID,
						Type:      discord.MessageTypeDefault,
						Content:   "trigger repost",
						Author:    discord.User{ID: base + 5, Username: "other-bot", Bot: true},
					},
				},
			}

			counter.Reset()
			if err := cmd.EventHandler(comp, ev); err != nil {
				t.Fatalf("OnEvent failed: %v", err)
			}

			queries := counter.Snapshot()
			var pinSelects, guildSelects int
			for _, q := range queries {
				upper := strings.ToUpper(strings.TrimSpace(q))
				if strings.HasPrefix(upper, "SELECT") && strings.Contains(q, "`message_pins`") {
					pinSelects++
				}
				if strings.HasPrefix(upper, "SELECT") && strings.Contains(q, "`guilds`") {
					guildSelects++
				}
			}
			if pinSelects != 1 {
				t.Errorf("executed %d message_pins SELECT(s), want 1; queries: %v", pinSelects, queries)
			}
			if guildSelects != tc.wantGuildReads {
				t.Errorf("executed %d guilds SELECT(s), want %d; queries: %v", guildSelects, tc.wantGuildReads, queries)
			}

			// Verify webhook username matches resolved locale.
			wantUsername := i18n.TranslateText(tc.wantResolvedLocale, "components.message.pin.username", nil)
			mu.Lock()
			var gotUsername string
			for _, r := range *reqs {
				if r.Method == http.MethodPost && strings.Contains(r.Path, "/webhooks/") {
					var payload map[string]any
					if err := json.Unmarshal(r.Body, &payload); err == nil {
						gotUsername, _ = payload["username"].(string)
					}
				}
			}
			mu.Unlock()
			if gotUsername != wantUsername {
				t.Errorf("webhook username = %q, want %q (locale %q)", gotUsername, wantUsername, tc.wantResolvedLocale)
			}
		})
	}
}

func TestMessageEventHandler_PinCacheInvalidation_AllMutationSites(t *testing.T) {
	const (
		appID     = snowflake.ID(95400)
		guildID   = snowflake.ID(95401)
		channelID = snowflake.ID(95402)
		webhookID = snowflake.ID(95403)
		userID    = snowflake.ID(95404)
	)
	comp, gdb, counter, client, _, _ := setupPinnedHotpathEnv(t, appID, guildID, channelID, webhookID, discord.LocaleJapanese)
	cmd := buildCommand()

	// 1. Warm negative cache for unpinned channel.
	if hasPin, err := comp.HasMessagePin(context.Background(), guildID, channelID); err != nil || hasPin {
		t.Fatalf("initial HasMessagePin = %v, %v; want false, nil", hasPin, err)
	}

	// 2. Pin create modal must update cache to present (true) without extra DB query.
	modalEvent := newPinCreateModalEvent(t, client, guildID, channelID, userID, "created sticky")
	if err := cmd.ModalHandlers["message:pin_create_modal"].Handler()(comp, modalEvent); err != nil {
		t.Fatalf("pin_create_modal failed: %v", err)
	}
	counter.Reset()
	if hasPin, err := comp.HasMessagePin(context.Background(), guildID, channelID); err != nil || !hasPin {
		t.Fatalf("HasMessagePin after pin_create_modal = %v, %v; want true, nil", hasPin, err)
	}
	if counter.Count() != 0 {
		t.Errorf("expected 0 DB queries after pin_create_modal cache update, got %d", counter.Count())
	}

	// 3. /message/pin/delete must update cache to absent (false).
	deleteCmdEvent := newPinDeleteInteractionEvent(t, client, guildID, channelID, userID)
	if err := cmd.CommandHandlers["/message/pin/delete"].Handler()(comp, deleteCmdEvent); err != nil {
		t.Fatalf("/message/pin/delete failed: %v", err)
	}
	counter.Reset()
	if hasPin, err := comp.HasMessagePin(context.Background(), guildID, channelID); err != nil || hasPin {
		t.Fatalf("HasMessagePin after /message/pin/delete = %v, %v; want false, nil", hasPin, err)
	}
	if counter.Count() != 0 {
		t.Errorf("expected 0 DB queries after /message/pin/delete cache update, got %d", counter.Count())
	}

	// 4. Re-create pin via modal, then delete pinned webhook message via GuildMessageDelete.
	if err := cmd.ModalHandlers["message:pin_create_modal"].Handler()(comp, modalEvent); err != nil {
		t.Fatalf("second pin_create_modal failed: %v", err)
	}
	var pin models.MessagePin
	if err := gdb.Where("channel_id = ?", channelID).First(&pin).Error; err != nil {
		t.Fatalf("load created pin: %v", err)
	}
	if pin.BeforeID == nil {
		t.Fatalf("expected BeforeID to be populated after pin_create_modal")
	}
	whID := webhookID
	delEv := &events.GuildMessageDelete{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    *pin.BeforeID,
			Message: discord.Message{
				ID:        *pin.BeforeID,
				ChannelID: channelID,
				WebhookID: &whID,
			},
		},
	}
	if err := cmd.EventHandler(comp, delEv); err != nil {
		t.Fatalf("GuildMessageDelete failed: %v", err)
	}
	counter.Reset()
	if hasPin, err := comp.HasMessagePin(context.Background(), guildID, channelID); err != nil || hasPin {
		t.Fatalf("HasMessagePin after GuildMessageDelete = %v, %v; want false, nil", hasPin, err)
	}
	if counter.Count() != 0 {
		t.Errorf("expected 0 DB queries after GuildMessageDelete cache update, got %d", counter.Count())
	}

	// 5. Out-of-band DB deletion self-heals on in-lock read during GuildMessageCreate.
	if err := gdb.Create(&models.MessagePin{GuildID: guildID, ChannelID: channelID, Content: "oob pin"}).Error; err != nil {
		t.Fatalf("seed oob pin: %v", err)
	}
	comp.SetMessagePinPresence(guildID, channelID, true)
	if err := gdb.Where("channel_id = ?", channelID).Delete(&models.MessagePin{}).Error; err != nil {
		t.Fatalf("delete oob pin directly: %v", err)
	}
	msgEv := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			GuildID:      guildID,
			ChannelID:    channelID,
			MessageID:    snowflake.ID(95410),
			Message: discord.Message{
				ID:        snowflake.ID(95410),
				ChannelID: channelID,
				Type:      discord.MessageTypeDefault,
				Content:   "trigger self-heal",
				Author:    discord.User{ID: snowflake.ID(95411), Username: "other-bot", Bot: true},
			},
		},
	}
	if err := cmd.EventHandler(comp, msgEv); err != nil {
		t.Fatalf("GuildMessageCreate self-heal failed: %v", err)
	}
	counter.Reset()
	if hasPin, err := comp.HasMessagePin(context.Background(), guildID, channelID); err != nil || hasPin {
		t.Fatalf("HasMessagePin after self-heal = %v, %v; want false, nil", hasPin, err)
	}
	if counter.Count() != 0 {
		t.Errorf("expected 0 DB queries after self-heal updated cache, got %d", counter.Count())
	}
}
