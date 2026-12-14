package message_test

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
	"gorm.io/gorm/schema"

	msgcmd "github.com/sabafly/gobot/bot/commands/message"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/i18n"
)

var loadLocalesOnce sync.Once

func ensureLocales(tb testing.TB) {
	tb.Helper()
	loadLocalesOnce.Do(func() {
		if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
			tb.Fatalf("failed to load locales: %v", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: http.Header{
			"Content-Type": []string{"application/json"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func createSQLiteTable(db *gorm.DB, model any) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return err
	}
	tableName := stmt.Schema.Table
	var columns []string
	var pks []string
	for _, field := range stmt.Schema.Fields {
		if field.DBName == "" {
			continue
		}
		colType := "TEXT"
		switch field.GORMDataType {
		case schema.Int, schema.Uint, schema.Bool:
			colType = "INTEGER"
		case schema.Float:
			colType = "REAL"
		case schema.Time:
			colType = "DATETIME"
		}
		if field.PrimaryKey {
			pks = append(pks, fmt.Sprintf("`%s`", field.DBName))
		}
		columns = append(columns, fmt.Sprintf("`%s` %s", field.DBName, colType))
	}
	var pkConstraint string
	if len(pks) > 0 {
		pkConstraint = fmt.Sprintf(", PRIMARY KEY (%s)", strings.Join(pks, ", "))
	}
	query := fmt.Sprintf("CREATE TABLE `%s` (%s%s)", tableName, strings.Join(columns, ", "), pkConstraint)
	return db.Exec(query).Error
}

func newTestComponents(tb testing.TB) (*components.Components, *gorm.DB) {
	tb.Helper()
	ensureLocales(tb)

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		tb.Fatalf("failed to open sqlite DB: %v", err)
	}
	// Limit SQLite in-memory connection pool to 1 so concurrent goroutines share the same in-memory DB.
	sqlDB, err := gdb.DB()
	if err != nil {
		tb.Fatalf("failed to get sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)

	for _, model := range []any{&models.Guild{}, &models.User{}, &models.MessagePin{}, &models.WordSuffix{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			tb.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func newMockClient(appID snowflake.ID, rt http.RoundTripper) *bot.Client {
	restClient := rest.New(rest.NewClient(
		"Bot test-token",
		rest.WithHTTPClient(&http.Client{Transport: rt}),
		rest.WithRateLimiter(rest.NewNoopRateLimiter()),
	))
	return &bot.Client{
		ApplicationID: appID,
		Rest:          restClient,
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
	}
}

func makeGuildTextChannel(tb testing.TB, guildID, channelID snowflake.ID) discord.GuildTextChannel {
	tb.Helper()
	var ch discord.GuildTextChannel
	data := fmt.Sprintf(`{"id":"%s","type":%d,"guild_id":"%s","name":"general"}`, channelID, discord.ChannelTypeGuildText, guildID)
	if err := json.Unmarshal([]byte(data), &ch); err != nil {
		tb.Fatalf("failed to unmarshal GuildTextChannel: %v", err)
	}
	return ch
}

func incomingWebhookJSON(webhookID, channelID, appID snowflake.ID, token string) string {
	return fmt.Sprintf(
		`{"id":"%s","type":1,"channel_id":"%s","name":"gobot","token":"%s","user":{"id":"%s","username":"gobot","discriminator":"0000","bot":true}}`,
		webhookID, channelID, token, appID,
	)
}

func newGuildMessageCreateEvent(client *bot.Client, guildID, channelID, messageID snowflake.ID, author discord.User, content string, webhookID *snowflake.ID) *events.GuildMessageCreate {
	return &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			MessageID:    messageID,
			Message: discord.Message{
				ID:        messageID,
				ChannelID: channelID,
				GuildID:   &guildID,
				Author:    author,
				Content:   content,
				Type:      discord.MessageTypeDefault,
				WebhookID: webhookID,
			},
			ChannelID: channelID,
			GuildID:   guildID,
		},
	}
}

func TestMessagePinRepostOrderAndCacheReuse(t *testing.T) {
	const (
		appID     = snowflake.ID(50001)
		guildID   = snowflake.ID(60001)
		channelID = snowflake.ID(70001)
		webhookID = snowflake.ID(80001)
		initialID = snowflake.ID(90001)
		repost1ID = snowflake.ID(90002)
		repost2ID = snowflake.ID(90003)
	)
	t.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	c, gdb := newTestComponents(t)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild", Locale: discord.LocaleEnglishUS}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}
	beforeID := initialID
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "pinned notice",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		t.Fatalf("failed to create pin: %v", err)
	}

	var (
		mu               sync.Mutex
		ops              []string
		getWebhooksCalls atomic.Int32
		sendSeq          atomic.Int32
	)
	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			getWebhooksCalls.Add(1)
			mu.Lock()
			ops = append(ops, "get_webhooks")
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "pin-tok")+"]"), nil
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, fmt.Sprintf("/channels/%s/messages/", channelID)):
			parts := strings.Split(r.URL.Path, "/")
			mu.Lock()
			ops = append(ops, "delete:"+parts[len(parts)-1])
			mu.Unlock()
			return jsonHTTPResponse(http.StatusNoContent, ""), nil
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, fmt.Sprintf("/webhooks/%s/pin-tok", webhookID)):
			n := sendSeq.Add(1)
			newID := repost1ID
			if n == 2 {
				newID = repost2ID
			}
			mu.Lock()
			ops = append(ops, "send:"+newID.String())
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":"%s","channel_id":"%s","content":"pinned notice"}`, newID, channelID)), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))
	client.Caches.AddChannel(makeGuildTextChannel(t, guildID, channelID))

	cmd := msgcmd.Command(c)
	botUser := discord.User{ID: snowflake.ID(111), Username: "someone", Bot: true}

	if err := cmd.EventHandler(c, newGuildMessageCreateEvent(client, guildID, channelID, snowflake.ID(91001), botUser, "msg1", nil)); err != nil {
		t.Fatalf("first GuildMessageCreate failed: %v", err)
	}
	if err := cmd.EventHandler(c, newGuildMessageCreateEvent(client, guildID, channelID, snowflake.ID(91002), botUser, "msg2", nil)); err != nil {
		t.Fatalf("second GuildMessageCreate failed: %v", err)
	}

	if got := getWebhooksCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetWebhooks call across 2 reposts, got %d", got)
	}

	wantOps := []string{
		"get_webhooks",
		"delete:" + initialID.String(),
		"send:" + repost1ID.String(),
		"delete:" + repost1ID.String(),
		"send:" + repost2ID.String(),
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ops) != len(wantOps) {
		t.Fatalf("expected ops %v, got %v", wantOps, ops)
	}
	for i := range wantOps {
		if ops[i] != wantOps[i] {
			t.Fatalf("op[%d] = %q, want %q (all ops: %v)", i, ops[i], wantOps[i], ops)
		}
	}

	var stored models.MessagePin
	if err := gdb.Where("channel_id = ?", channelID).First(&stored).Error; err != nil {
		t.Fatalf("failed to reload pin: %v", err)
	}
	if stored.BeforeID == nil || *stored.BeforeID != repost2ID {
		t.Fatalf("expected BeforeID %s, got %v", repost2ID, stored.BeforeID)
	}
}

func TestMessagePinReloadsUnderLockWhenDeleted(t *testing.T) {
	const (
		appID     = snowflake.ID(50002)
		guildID   = snowflake.ID(60002)
		channelID = snowflake.ID(70002)
		webhookID = snowflake.ID(80002)
		initialID = snowflake.ID(90010)
	)
	t.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	c, gdb := newTestComponents(t)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild", Locale: discord.LocaleEnglishUS}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}
	beforeID := initialID
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "pinned notice",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		t.Fatalf("failed to create pin: %v", err)
	}

	webhookFetched := make(chan struct{})
	var (
		deleteCalls atomic.Int32
		sendCalls   atomic.Int32
	)
	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			close(webhookFetched)
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "pin-tok")+"]"), nil
		case r.Method == http.MethodDelete:
			deleteCalls.Add(1)
			return jsonHTTPResponse(http.StatusNoContent, ""), nil
		case r.Method == http.MethodPost:
			sendCalls.Add(1)
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":"99999","channel_id":"%s"}`, channelID)), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))
	client.Caches.AddChannel(makeGuildTextChannel(t, guildID, channelID))

	// Hold the message_pin mutex before invoking the handler.
	pinMu := c.GetLock("message_pin").Mutex(channelID)
	pinMu.Lock()

	cmd := msgcmd.Command(c)
	done := make(chan error, 1)
	go func() {
		err := cmd.EventHandler(c, newGuildMessageCreateEvent(
			client, guildID, channelID, snowflake.ID(91010),
			discord.User{ID: snowflake.ID(112), Bot: true}, "hello", nil,
		))
		if err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	// Webhook resolution must complete while the mutex is still held!
	select {
	case <-webhookFetched:
	case <-time.After(2 * time.Second):
		pinMu.Unlock()
		t.Fatal("timed out waiting for GetWebhookMessenger to run outside message_pin mutex")
	}

	// Delete the pin while the handler is waiting to acquire the mutex.
	if err := gdb.Where("channel_id = ?", channelID).Delete(&models.MessagePin{}).Error; err != nil {
		pinMu.Unlock()
		t.Fatalf("failed to delete pin: %v", err)
	}
	pinMu.Unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("handler returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handler to finish")
	}

	if got := deleteCalls.Load(); got != 0 {
		t.Fatalf("expected 0 DeleteMessage calls after pin deletion, got %d", got)
	}
	if got := sendCalls.Load(); got != 0 {
		t.Fatalf("expected 0 SendWebhook calls after pin deletion, got %d", got)
	}
}

func TestMessagePinSelfWebhookSkipsWithoutLocking(t *testing.T) {
	const (
		appID     = snowflake.ID(50003)
		guildID   = snowflake.ID(60003)
		channelID = snowflake.ID(70003)
		webhookID = snowflake.ID(80003)
	)
	t.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	c, gdb := newTestComponents(t)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild"}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}
	if err := gdb.Create(&models.MessagePin{GuildID: guildID, ChannelID: channelID, Content: "pin"}).Error; err != nil {
		t.Fatalf("failed to create pin: %v", err)
	}

	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)) {
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "pin-tok")+"]"), nil
		}
		return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
	}))
	client.Caches.AddChannel(makeGuildTextChannel(t, guildID, channelID))

	// Lock the channel mutex for the entire test; self-webhook event must NOT deadlock.
	pinMu := c.GetLock("message_pin").Mutex(channelID)
	pinMu.Lock()
	defer pinMu.Unlock()

	whID := webhookID
	cmd := msgcmd.Command(c)
	done := make(chan error, 1)
	go func() {
		err := cmd.EventHandler(c, newGuildMessageCreateEvent(
			client, guildID, channelID, snowflake.ID(91020),
			discord.User{ID: webhookID, Bot: true}, "pin", &whID,
		))
		if err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil error for self-webhook message, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("self-webhook message blocked on message_pin mutex")
	}
}

func TestMessagePinForbiddenLeavesGuildWithoutLocking(t *testing.T) {
	const (
		appID     = snowflake.ID(50004)
		guildID   = snowflake.ID(60004)
		channelID = snowflake.ID(70004)
	)
	t.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	c, gdb := newTestComponents(t)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild"}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}
	if err := gdb.Create(&models.MessagePin{GuildID: guildID, ChannelID: channelID, Content: "pin"}).Error; err != nil {
		t.Fatalf("failed to create pin: %v", err)
	}

	var leaveGuildCalls atomic.Int32
	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			return jsonHTTPResponse(http.StatusForbidden, `{"code":50013,"message":"Missing Permissions"}`), nil
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/users/@me/guilds/%s", guildID)):
			leaveGuildCalls.Add(1)
			return jsonHTTPResponse(http.StatusNoContent, ""), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))
	client.Caches.AddChannel(makeGuildTextChannel(t, guildID, channelID))

	// Lock the channel mutex; 403 -> LeaveGuild must run before locking and not deadlock.
	pinMu := c.GetLock("message_pin").Mutex(channelID)
	pinMu.Lock()
	defer pinMu.Unlock()

	cmd := msgcmd.Command(c)
	done := make(chan error, 1)
	go func() {
		err := cmd.EventHandler(c, newGuildMessageCreateEvent(
			client, guildID, channelID, snowflake.ID(91030),
			discord.User{ID: snowflake.ID(113), Bot: true}, "hi", nil,
		))
		if err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil error after LeaveGuild succeeds, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("403 LeaveGuild path blocked on message_pin mutex")
	}

	if got := leaveGuildCalls.Load(); got != 1 {
		t.Fatalf("expected 1 LeaveGuild call on 403, got %d", got)
	}
}

func TestGuildMessageDeleteNonWebhookEarlyReturnAndWebhookDelete(t *testing.T) {
	const (
		appID     = snowflake.ID(50005)
		guildID   = snowflake.ID(60005)
		channelID = snowflake.ID(70005)
		webhookID = snowflake.ID(80005)
		pinMsgID  = snowflake.ID(90050)
	)

	c, gdb := newTestComponents(t)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild"}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}
	beforeID := pinMsgID
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "pin",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		t.Fatalf("failed to create pin: %v", err)
	}

	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
	}))
	cmd := msgcmd.Command(c)

	// 1. Non-webhook delete returns early before TryLock (pin remains untouched even when unlocked).
	gID := guildID
	nonWebhookDel := &events.GuildMessageDelete{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			MessageID:    pinMsgID,
			Message: discord.Message{
				ID:        pinMsgID,
				ChannelID: channelID,
				GuildID:   &gID,
				WebhookID: nil,
			},
			ChannelID: channelID,
			GuildID:   guildID,
		},
	}
	if err := cmd.EventHandler(c, nonWebhookDel); err != nil {
		t.Fatalf("non-webhook GuildMessageDelete failed: %v", err)
	}
	var count int64
	gdb.Model(&models.MessagePin{}).Where("channel_id = ?", channelID).Count(&count)
	if count != 1 {
		t.Fatalf("expected pin to remain after non-webhook delete, got count=%d", count)
	}

	// 2. Webhook delete matching BeforeID removes the pin when unlocked.
	whID := webhookID
	webhookDel := &events.GuildMessageDelete{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			MessageID:    pinMsgID,
			Message: discord.Message{
				ID:        pinMsgID,
				ChannelID: channelID,
				GuildID:   &gID,
				WebhookID: &whID,
			},
			ChannelID: channelID,
			GuildID:   guildID,
		},
	}
	if err := cmd.EventHandler(c, webhookDel); err != nil {
		t.Fatalf("webhook GuildMessageDelete failed: %v", err)
	}
	gdb.Model(&models.MessagePin{}).Where("channel_id = ?", channelID).Count(&count)
	if count != 0 {
		t.Fatalf("expected pin to be deleted on matching webhook message delete, got count=%d", count)
	}
}

func TestWordSuffixWebhookNarrowsLockScope(t *testing.T) {
	const (
		appID      = snowflake.ID(50006)
		guildID    = snowflake.ID(60006)
		channelID  = snowflake.ID(70006)
		webhookID  = snowflake.ID(80006)
		authorID   = snowflake.ID(10006)
		replyMsgID = snowflake.ID(90060)
		replyAuth  = snowflake.ID(10007)
		msgID      = snowflake.ID(90061)
	)
	t.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	c, gdb := newTestComponents(t)
	gID := guildID
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "TestGuild"}).Error; err != nil {
		t.Fatalf("failed to create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: authorID, Name: "Alice"}).Error; err != nil {
		t.Fatalf("failed to create user: %v", err)
	}
	if err := gdb.Create(&models.WordSuffix{
		GuildID: &gID,
		OwnerID: authorID,
		Suffix:  "にゃ",
		Rule:    msgcmd.WordSuffixRuleWebhook,
	}).Error; err != nil {
		t.Fatalf("failed to create word suffix: %v", err)
	}

	var (
		mu             sync.Mutex
		lockStates     = map[string]bool{}
		sentContent    string
		sentRepliedUsr bool
	)

	isLocked := func() bool {
		m := c.GetLock("message_pin").Mutex(channelID)
		if m.TryLock() {
			m.Unlock()
			return false
		}
		return true
	}

	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/guilds/%s/members/%s", guildID, authorID)):
			mu.Lock()
			lockStates["get_member"] = isLocked()
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"user":{"id":"%s","username":"Alice"},"nick":"Ali"}`, authorID)), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/messages/%s", channelID, replyMsgID)):
			mu.Lock()
			lockStates["get_message"] = isLocked()
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":"%s","channel_id":"%s","author":{"id":"%s","username":"Bob"}}`, replyMsgID, channelID, replyAuth)), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s", channelID)):
			mu.Lock()
			lockStates["get_channel"] = isLocked()
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":"%s","type":0,"guild_id":"%s","name":"general"}`, channelID, guildID)), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			mu.Lock()
			lockStates["get_webhooks"] = isLocked()
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "suf-tok")+"]"), nil
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/messages/%s", channelID, msgID)):
			mu.Lock()
			lockStates["delete_message"] = isLocked()
			mu.Unlock()
			return jsonHTTPResponse(http.StatusNoContent, ""), nil
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, fmt.Sprintf("/webhooks/%s/suf-tok", webhookID)):
			bodyBytes, _ := io.ReadAll(r.Body)
			var payload struct {
				Content         string `json:"content"`
				AllowedMentions struct {
					RepliedUser bool `json:"replied_user"`
				} `json:"allowed_mentions"`
			}
			_ = json.Unmarshal(bodyBytes, &payload)
			mu.Lock()
			lockStates["send_webhook"] = isLocked()
			sentContent = payload.Content
			sentRepliedUsr = payload.AllowedMentions.RepliedUser
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":"99991","channel_id":"%s"}`, channelID)), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))

	chID := channelID
	rMsgID := replyMsgID
	ev := newGuildMessageCreateEvent(
		client, guildID, channelID, msgID,
		discord.User{ID: authorID, Username: "Alice"},
		"こんにちは→→",
		nil,
	)
	ev.Message.Mentions = []discord.User{{ID: replyAuth, Username: "Bob"}}
	ev.Message.MessageReference = &discord.MessageReference{
		ChannelID: &chID,
		MessageID: &rMsgID,
	}

	cmd := msgcmd.Command(c)
	if err := cmd.EventHandler(c, ev); err != nil {
		t.Fatalf("WordSuffixRuleWebhook handler failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, op := range []string{"get_member", "get_message", "get_channel", "get_webhooks"} {
		if locked, ok := lockStates[op]; !ok || locked {
			t.Fatalf("expected %s to run OUTSIDE message_pin mutex (seen=%v, locked=%v)", op, ok, locked)
		}
	}
	for _, op := range []string{"delete_message", "send_webhook"} {
		if locked, ok := lockStates[op]; !ok || !locked {
			t.Fatalf("expected %s to run INSIDE message_pin mutex (seen=%v, locked=%v)", op, ok, locked)
		}
	}
	if sentContent != "こんにちはにゃ→→" {
		t.Fatalf("expected formatted suffix content %q, got %q", "こんにちはにゃ→→", sentContent)
	}
	if !sentRepliedUsr {
		t.Fatal("expected AllowedMentions.RepliedUser to be true")
	}
}

func BenchmarkMessagePinRepost_WarmCache(b *testing.B) {
	const (
		appID     = snowflake.ID(51001)
		guildID   = snowflake.ID(61001)
		channelID = snowflake.ID(71001)
		webhookID = snowflake.ID(81001)
	)
	b.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	c, gdb := newTestComponents(b)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "BenchGuild", Locale: discord.LocaleEnglishUS}).Error; err != nil {
		b.Fatalf("failed to create guild: %v", err)
	}
	beforeID := snowflake.ID(95000)
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "bench pin",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		b.Fatalf("failed to create pin: %v", err)
	}

	var (
		getWebhooksCalls atomic.Int64
		msgSeq           atomic.Int64
	)
	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			getWebhooksCalls.Add(1)
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "bench-tok")+"]"), nil
		case r.Method == http.MethodDelete:
			return jsonHTTPResponse(http.StatusNoContent, ""), nil
		case r.Method == http.MethodPost:
			id := snowflake.ID(95001 + msgSeq.Add(1))
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":"%s","channel_id":"%s"}`, id, channelID)), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))
	client.Caches.AddChannel(makeGuildTextChannel(b, guildID, channelID))

	cmd := msgcmd.Command(c)
	author := discord.User{ID: snowflake.ID(201), Bot: true}

	// Warm the webhook cache.
	if err := cmd.EventHandler(c, newGuildMessageCreateEvent(client, guildID, channelID, snowflake.ID(96000), author, "warmup", nil)); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}
	getWebhooksCalls.Store(0)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Reset RateLimit so every iteration performs a full repost.
		gdb.Model(&models.MessagePin{}).Where("channel_id = ?", channelID).Update("rate_limit", "[]")
		if err := cmd.EventHandler(c, newGuildMessageCreateEvent(client, guildID, channelID, snowflake.ID(96001+i), author, "msg", nil)); err != nil {
			b.Fatalf("handler failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(getWebhooksCalls.Load())/float64(b.N), "get_webhooks/op")
}

func BenchmarkMessagePinMutexHold_Concurrent(b *testing.B) {
	const (
		appID     = snowflake.ID(51002)
		guildID   = snowflake.ID(61002)
		channelID = snowflake.ID(71002)
		webhookID = snowflake.ID(81002)
		workers   = 4
	)
	b.Cleanup(func() { discordutil.InvalidateWebhookCache(appID, channelID) })
	discordutil.InvalidateWebhookCache(appID, channelID)

	c, gdb := newTestComponents(b)
	if err := gdb.Create(&models.Guild{ID: guildID, Name: "BenchGuild", Locale: discord.LocaleEnglishUS}).Error; err != nil {
		b.Fatalf("failed to create guild: %v", err)
	}
	beforeID := snowflake.ID(97000)
	if err := gdb.Create(&models.MessagePin{
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "bench pin",
		BeforeID:  &beforeID,
	}).Error; err != nil {
		b.Fatalf("failed to create pin: %v", err)
	}

	var (
		getWebhooksCalls atomic.Int64
		msgSeq           atomic.Int64
	)
	client := newMockClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			getWebhooksCalls.Add(1)
			time.Sleep(500 * time.Microsecond)
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "bench-tok")+"]"), nil
		case r.Method == http.MethodDelete:
			time.Sleep(100 * time.Microsecond)
			return jsonHTTPResponse(http.StatusNoContent, ""), nil
		case r.Method == http.MethodPost:
			time.Sleep(100 * time.Microsecond)
			id := snowflake.ID(97001 + msgSeq.Add(1))
			return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":"%s","channel_id":"%s"}`, id, channelID)), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))
	client.Caches.AddChannel(makeGuildTextChannel(b, guildID, channelID))

	cmd := msgcmd.Command(c)
	author := discord.User{ID: snowflake.ID(202), Bot: true}

	// Warm cache before concurrent measurement.
	if err := cmd.EventHandler(c, newGuildMessageCreateEvent(client, guildID, channelID, snowflake.ID(98000), author, "warmup", nil)); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}
	getWebhooksCalls.Store(0)

	b.ResetTimer()
	var totalLockWaitNs atomic.Int64
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func(workerIdx int) {
				defer wg.Done()
				ev := newGuildMessageCreateEvent(client, guildID, channelID, snowflake.ID(98001+i*workers+workerIdx), author, "msg", nil)
				if err := cmd.EventHandler(c, ev); err != nil {
					b.Errorf("handler failed: %v", err)
				}
			}(w)
		}
		// Measure mutex acquisition wait from a concurrent observer while workers run.
		startWait := time.Now()
		mu := c.GetLock("message_pin").Mutex(channelID)
		mu.Lock()
		waitDur := time.Since(startWait)
		mu.Unlock()
		totalLockWaitNs.Add(waitDur.Nanoseconds())
		wg.Wait()
	}
	b.StopTimer()
	b.ReportMetric(float64(getWebhooksCalls.Load())/float64(b.N), "get_webhooks/op")
	b.ReportMetric(float64(totalLockWaitNs.Load())/float64(b.N), "lock_wait_ns/op")
}
