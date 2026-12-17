package discordutil

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

func makeGuildTextChannel(tb testing.TB, channelID snowflake.ID) discord.GuildTextChannel {
	tb.Helper()
	var ch discord.GuildTextChannel
	data := fmt.Sprintf(`{"id":"%s","type":%d,"guild_id":"1","name":"general"}`, channelID, discord.ChannelTypeGuildText)
	if err := json.Unmarshal([]byte(data), &ch); err != nil {
		tb.Fatalf("failed to unmarshal GuildTextChannel: %v", err)
	}
	return ch
}

func makeGuildThread(tb testing.TB, chType discord.ChannelType, parentID, threadID snowflake.ID) discord.GuildThread {
	tb.Helper()
	var ch discord.GuildThread
	data := fmt.Sprintf(`{"id":"%s","type":%d,"guild_id":"1","parent_id":"%s","name":"thread"}`, threadID, chType, parentID)
	if err := json.Unmarshal([]byte(data), &ch); err != nil {
		tb.Fatalf("failed to unmarshal GuildThread: %v", err)
	}
	return ch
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

func newMockBotClient(appID snowflake.ID, rt http.RoundTripper) *bot.Client {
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

func incomingWebhookJSON(webhookID, channelID, appID snowflake.ID, token string) string {
	return fmt.Sprintf(
		`{"id":"%s","type":1,"channel_id":"%s","name":"gobot","token":"%s","user":{"id":"%s","username":"gobot","discriminator":"0000","bot":true}}`,
		webhookID, channelID, token, appID,
	)
}

func messageJSON(msgID, channelID snowflake.ID) string {
	return fmt.Sprintf(`{"id":"%s","channel_id":"%s","content":"ok"}`, msgID, channelID)
}

func TestWebhookCacheHitAndInvalidate(t *testing.T) {
	const (
		appID     = snowflake.ID(10001)
		channelID = snowflake.ID(20001)
		webhookID = snowflake.ID(30001)
	)
	t.Cleanup(func() { InvalidateWebhookCache(appID, channelID) })
	InvalidateWebhookCache(appID, channelID)

	var getWebhooksCalls atomic.Int32
	client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)) {
			getWebhooksCalls.Add(1)
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "tok-1")+"]"), nil
		}
		return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
	}))

	ch := makeGuildTextChannel(t, channelID)

	m1, err := GetWebhookMessenger(client, ch)
	if err != nil {
		t.Fatalf("first GetWebhookMessenger failed: %v", err)
	}
	m2, err := GetWebhookMessenger(client, ch)
	if err != nil {
		t.Fatalf("second GetWebhookMessenger failed: %v", err)
	}
	if m1.Webhook().ID() != webhookID || m2.Webhook().ID() != webhookID {
		t.Fatalf("expected webhook ID %s, got %s and %s", webhookID, m1.Webhook().ID(), m2.Webhook().ID())
	}
	if got := getWebhooksCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetWebhooks call on warm cache, got %d", got)
	}

	InvalidateWebhookCache(appID, channelID)

	if _, err := GetWebhookMessenger(client, ch); err != nil {
		t.Fatalf("GetWebhookMessenger after invalidate failed: %v", err)
	}
	if got := getWebhooksCalls.Load(); got != 2 {
		t.Fatalf("expected 2 GetWebhooks calls after invalidate, got %d", got)
	}
}

func TestWebhookCacheThreadSharesParentChannelKey(t *testing.T) {
	const (
		appID     = snowflake.ID(10002)
		parentID  = snowflake.ID(20002)
		thread1ID = snowflake.ID(20003)
		thread2ID = snowflake.ID(20004)
		webhookID = snowflake.ID(30002)
	)
	t.Cleanup(func() { InvalidateWebhookCache(appID, parentID) })
	InvalidateWebhookCache(appID, parentID)

	var (
		getWebhooksCalls atomic.Int32
		seenThreadIDs    []string
		mu               sync.Mutex
	)
	client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", parentID)):
			getWebhooksCalls.Add(1)
			return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, parentID, appID, "tok-parent")+"]"), nil
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, fmt.Sprintf("/webhooks/%s/tok-parent", webhookID)):
			mu.Lock()
			seenThreadIDs = append(seenThreadIDs, r.URL.Query().Get("thread_id"))
			mu.Unlock()
			return jsonHTTPResponse(http.StatusOK, messageJSON(40001, parentID)), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))

	th1 := makeGuildThread(t, discord.ChannelTypeGuildPublicThread, parentID, thread1ID)
	th2 := makeGuildThread(t, discord.ChannelTypeGuildPrivateThread, parentID, thread2ID)
	parentCh := makeGuildTextChannel(t, parentID)

	m1, err := GetWebhookMessenger(client, th1)
	if err != nil {
		t.Fatalf("thread 1 GetWebhookMessenger failed: %v", err)
	}
	m2, err := GetWebhookMessenger(client, th2)
	if err != nil {
		t.Fatalf("thread 2 GetWebhookMessenger failed: %v", err)
	}
	mp, err := GetWebhookMessenger(client, parentCh)
	if err != nil {
		t.Fatalf("parent channel GetWebhookMessenger failed: %v", err)
	}

	if got := getWebhooksCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetWebhooks call shared across parent and threads, got %d", got)
	}
	if m1.Webhook().ID() != webhookID || m2.Webhook().ID() != webhookID || mp.Webhook().ID() != webhookID {
		t.Fatalf("expected all messengers to share webhook %s", webhookID)
	}

	if _, err := m1.SendWebhook(NewMessageBuilder().SetContent("t1"), "", "", ""); err != nil {
		t.Fatalf("thread 1 SendWebhook failed: %v", err)
	}
	if _, err := m2.SendWebhook(NewMessageBuilder().SetContent("t2"), "", "", ""); err != nil {
		t.Fatalf("thread 2 SendWebhook failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenThreadIDs) != 2 || seenThreadIDs[0] != thread1ID.String() || seenThreadIDs[1] != thread2ID.String() {
		t.Fatalf("expected thread_id queries [%s, %s], got %v", thread1ID, thread2ID, seenThreadIDs)
	}
}

func TestWebhookCacheConcurrentMissDeduplication(t *testing.T) {
	const (
		appID     = snowflake.ID(10003)
		channelID = snowflake.ID(20005)
		webhookID = snowflake.ID(30003)
		workers   = 16
	)
	t.Cleanup(func() { InvalidateWebhookCache(appID, channelID) })
	InvalidateWebhookCache(appID, channelID)

	var (
		getCalls    atomic.Int32
		createCalls atomic.Int32
	)
	client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			getCalls.Add(1)
			time.Sleep(20 * time.Millisecond)
			return jsonHTTPResponse(http.StatusOK, `[]`), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)):
			createCalls.Add(1)
			return jsonHTTPResponse(http.StatusOK, incomingWebhookJSON(webhookID, channelID, appID, "tok-created")), nil
		default:
			return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
		}
	}))

	ch := makeGuildTextChannel(t, channelID)
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]snowflake.ID, workers)
	errs := make([]error, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			m, err := GetWebhookMessenger(client, ch)
			errs[idx] = err
			if m != nil {
				results[idx] = m.Webhook().ID()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if results[i] != webhookID {
			t.Fatalf("worker %d got webhook ID %s, want %s", i, results[i], webhookID)
		}
	}
	if got := getCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetWebhooks call for concurrent misses, got %d", got)
	}
	if got := createCalls.Load(); got != 1 {
		t.Fatalf("expected 1 CreateWebhook call for concurrent misses, got %d", got)
	}
}

func TestWebhookStaleInvalidationAndSingleRetry(t *testing.T) {
	tests := []struct {
		name       string
		isThread   bool
		op         string
		statusCode int
		errCode    rest.JSONErrorCode
	}{
		{name: "channel_send_404_10015", isThread: false, op: "send", statusCode: http.StatusNotFound, errCode: rest.JSONErrorCodeUnknownWebhook},
		{name: "channel_send_401_50027", isThread: false, op: "send", statusCode: http.StatusUnauthorized, errCode: rest.JSONErrorCodeInvalidWebhookToken},
		{name: "channel_update_404_10015", isThread: false, op: "update", statusCode: http.StatusNotFound, errCode: rest.JSONErrorCodeUnknownWebhook},
		{name: "channel_delete_401_50027", isThread: false, op: "delete", statusCode: http.StatusUnauthorized, errCode: rest.JSONErrorCodeInvalidWebhookToken},
		{name: "thread_send_404_10015", isThread: true, op: "send", statusCode: http.StatusNotFound, errCode: rest.JSONErrorCodeUnknownWebhook},
		{name: "thread_send_401_50027", isThread: true, op: "send", statusCode: http.StatusUnauthorized, errCode: rest.JSONErrorCodeInvalidWebhookToken},
		{name: "thread_update_401_50027", isThread: true, op: "update", statusCode: http.StatusUnauthorized, errCode: rest.JSONErrorCodeInvalidWebhookToken},
		{name: "thread_delete_404_10015", isThread: true, op: "delete", statusCode: http.StatusNotFound, errCode: rest.JSONErrorCodeUnknownWebhook},
	}

	for idx, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			appID := snowflake.ID(11000 + idx)
			channelID := snowflake.ID(21000 + idx)
			threadID := snowflake.ID(22000 + idx)
			oldWebhookID := snowflake.ID(31000 + idx)
			newWebhookID := snowflake.ID(32000 + idx)
			msgID := snowflake.ID(41000 + idx)

			t.Cleanup(func() { InvalidateWebhookCache(appID, channelID) })
			InvalidateWebhookCache(appID, channelID)

			var (
				getWebhooksCalls atomic.Int32
				oldOpCalls       atomic.Int32
				newOpCalls       atomic.Int32
			)

			client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)) {
					n := getWebhooksCalls.Add(1)
					if n == 1 {
						return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(oldWebhookID, channelID, appID, "old-tok")+"]"), nil
					}
					return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(newWebhookID, channelID, appID, "new-tok")+"]"), nil
				}

				if strings.Contains(r.URL.Path, fmt.Sprintf("/webhooks/%s/old-tok", oldWebhookID)) {
					oldOpCalls.Add(1)
					return jsonHTTPResponse(tc.statusCode, fmt.Sprintf(`{"code":%d,"message":"stale webhook"}`, tc.errCode)), nil
				}

				if strings.Contains(r.URL.Path, fmt.Sprintf("/webhooks/%s/new-tok", newWebhookID)) {
					newOpCalls.Add(1)
					if r.Method == http.MethodDelete {
						return jsonHTTPResponse(http.StatusNoContent, ""), nil
					}
					return jsonHTTPResponse(http.StatusOK, messageJSON(msgID, channelID)), nil
				}

				return jsonHTTPResponse(http.StatusNotFound, `{"code":0,"message":"unexpected"}`), nil
			}))

			var ch discord.Channel
			if tc.isThread {
				ch = makeGuildThread(t, discord.ChannelTypeGuildPublicThread, channelID, threadID)
			} else {
				ch = makeGuildTextChannel(t, channelID)
			}

			m, err := GetWebhookMessenger(client, ch)
			if err != nil {
				t.Fatalf("GetWebhookMessenger failed: %v", err)
			}

			runOp := func() error {
				switch tc.op {
				case "send":
					_, err := m.SendWebhook(NewMessageBuilder().SetContent("hello"), "bot", "", "")
					return err
				case "update":
					_, err := m.Update(msgID, NewMessageBuilder().SetContent("updated"))
					return err
				case "delete":
					return m.Delete(msgID)
				default:
					t.Fatalf("unknown op %s", tc.op)
					return nil
				}
			}

			if err := runOp(); err != nil {
				t.Fatalf("expected operation to succeed after refresh+retry, got error: %v", err)
			}

			if got := oldOpCalls.Load(); got != 1 {
				t.Fatalf("expected 1 attempt with stale webhook, got %d", got)
			}
			if got := newOpCalls.Load(); got != 1 {
				t.Fatalf("expected 1 retry with refreshed webhook, got %d", got)
			}
			if got := getWebhooksCalls.Load(); got != 2 {
				t.Fatalf("expected 2 GetWebhooks calls (initial + refresh), got %d", got)
			}
			if m.Webhook().ID() != newWebhookID {
				t.Fatalf("expected messenger webhook updated to %s, got %s", newWebhookID, m.Webhook().ID())
			}

			// Subsequent operation should reuse the refreshed webhook without refetching.
			if err := runOp(); err != nil {
				t.Fatalf("subsequent op failed: %v", err)
			}
			if got := getWebhooksCalls.Load(); got != 2 {
				t.Fatalf("expected cached refreshed webhook to avoid extra GetWebhooks, got %d", got)
			}
			if got := newOpCalls.Load(); got != 2 {
				t.Fatalf("expected 2 total calls on refreshed webhook, got %d", got)
			}
		})
	}
}

func TestWebhookStaleSingleRetryLimitAndNonStale404(t *testing.T) {
	t.Run("persistent_10015_retries_only_once", func(t *testing.T) {
		const (
			appID     = snowflake.ID(12001)
			channelID = snowflake.ID(22001)
			webhookID = snowflake.ID(32001)
		)
		t.Cleanup(func() { InvalidateWebhookCache(appID, channelID) })
		InvalidateWebhookCache(appID, channelID)

		var (
			getCalls  atomic.Int32
			sendCalls atomic.Int32
		)
		client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)) {
				getCalls.Add(1)
				return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "tok")+"]"), nil
			}
			sendCalls.Add(1)
			return jsonHTTPResponse(http.StatusNotFound, `{"code":10015,"message":"Unknown Webhook"}`), nil
		}))

		m, err := GetWebhookMessenger(client, makeGuildTextChannel(t, channelID))
		if err != nil {
			t.Fatalf("GetWebhookMessenger failed: %v", err)
		}

		if _, err := m.SendWebhook(NewMessageBuilder().SetContent("fail"), "", "", ""); err == nil {
			t.Fatal("expected error on persistent 10015, got nil")
		}
		if got := sendCalls.Load(); got != 2 {
			t.Fatalf("expected exactly 2 send attempts (initial + 1 retry), got %d", got)
		}
		if got := getCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetWebhooks calls, got %d", got)
		}
	})

	t.Run("unknown_message_10008_does_not_invalidate_or_retry", func(t *testing.T) {
		const (
			appID     = snowflake.ID(12002)
			channelID = snowflake.ID(22002)
			webhookID = snowflake.ID(32002)
			msgID     = snowflake.ID(42002)
		)
		t.Cleanup(func() { InvalidateWebhookCache(appID, channelID) })
		InvalidateWebhookCache(appID, channelID)

		var (
			getCalls    atomic.Int32
			deleteCalls atomic.Int32
		)
		client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/channels/%s/webhooks", channelID)) {
				getCalls.Add(1)
				return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "tok")+"]"), nil
			}
			deleteCalls.Add(1)
			return jsonHTTPResponse(http.StatusNotFound, `{"code":10008,"message":"Unknown Message"}`), nil
		}))

		m, err := GetWebhookMessenger(client, makeGuildTextChannel(t, channelID))
		if err != nil {
			t.Fatalf("GetWebhookMessenger failed: %v", err)
		}

		if err := m.Delete(msgID); err == nil {
			t.Fatal("expected error on 10008 Unknown Message, got nil")
		}
		if got := deleteCalls.Load(); got != 1 {
			t.Fatalf("expected 1 delete attempt without retry, got %d", got)
		}
		if got := getCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetWebhooks call without invalidation, got %d", got)
		}
	})
}

func BenchmarkGetWebhookMessenger_WarmCache(b *testing.B) {
	const (
		appID     = snowflake.ID(13001)
		channelID = snowflake.ID(23001)
		webhookID = snowflake.ID(33001)
	)
	b.Cleanup(func() { InvalidateWebhookCache(appID, channelID) })
	InvalidateWebhookCache(appID, channelID)

	var getCalls atomic.Int64
	client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		getCalls.Add(1)
		return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "tok")+"]"), nil
	}))
	ch := makeGuildTextChannel(b, channelID)

	if _, err := GetWebhookMessenger(client, ch); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}
	getCalls.Store(0)

	b.ResetTimer()
	for b.Loop() {
		if _, err := GetWebhookMessenger(client, ch); err != nil {
			b.Fatalf("GetWebhookMessenger failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(getCalls.Load())/float64(b.N), "get_webhooks/op")
}

func BenchmarkGetWebhookMessenger_ColdUncached(b *testing.B) {
	const (
		appID     = snowflake.ID(13002)
		channelID = snowflake.ID(23002)
		webhookID = snowflake.ID(33002)
	)
	b.Cleanup(func() { InvalidateWebhookCache(appID, channelID) })

	var getCalls atomic.Int64
	client := newMockBotClient(appID, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		getCalls.Add(1)
		return jsonHTTPResponse(http.StatusOK, "["+incomingWebhookJSON(webhookID, channelID, appID, "tok")+"]"), nil
	}))
	ch := makeGuildTextChannel(b, channelID)

	b.ResetTimer()
	for b.Loop() {
		InvalidateWebhookCache(appID, channelID)
		if _, err := GetWebhookMessenger(client, ch); err != nil {
			b.Fatalf("GetWebhookMessenger failed: %v", err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(getCalls.Load())/float64(b.N), "get_webhooks/op")
}
