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

package discordutil

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

var (
	WebhookDefaultName                 = "gobot"
	WebhookDefaultAvatar *discord.Icon = nil
	ErrUnsupportedType                 = errors.New("unsupported channel type")
)

type webhookCacheKey struct {
	applicationID snowflake.ID
	channelID     snowflake.ID
}

type webhookCall struct {
	done    chan struct{}
	webhook discord.IncomingWebhook
	err     error
}

type webhookCache struct {
	mu       sync.Mutex
	entries  map[webhookCacheKey]discord.IncomingWebhook
	inFlight map[webhookCacheKey]*webhookCall
}

var defaultWebhookCache = &webhookCache{
	entries:  make(map[webhookCacheKey]discord.IncomingWebhook),
	inFlight: make(map[webhookCacheKey]*webhookCall),
}

// InvalidateWebhookCache evicts any cached webhook entry for the given
// application ID and owning channel ID.
func InvalidateWebhookCache(applicationID, channelID snowflake.ID) {
	defaultWebhookCache.invalidate(webhookCacheKey{
		applicationID: applicationID,
		channelID:     channelID,
	})
}

func (c *webhookCache) invalidate(key webhookCacheKey) {
	c.mu.Lock()
	delete(c.entries, key)
	delete(c.inFlight, key)
	c.mu.Unlock()
}

func (c *webhookCache) invalidateIfMatch(key webhookCacheKey, stale discord.IncomingWebhook) {
	c.mu.Lock()
	if cached, ok := c.entries[key]; ok && cached.ID() == stale.ID() && cached.Token == stale.Token {
		delete(c.entries, key)
	}
	c.mu.Unlock()
}

func (c *webhookCache) getOrFetch(client *bot.Client, channelID snowflake.ID) (discord.IncomingWebhook, error) {
	key := webhookCacheKey{
		applicationID: client.ApplicationID,
		channelID:     channelID,
	}

	c.mu.Lock()
	if wh, ok := c.entries[key]; ok {
		c.mu.Unlock()
		return wh, nil
	}
	if call, ok := c.inFlight[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.webhook, call.err
	}
	call := &webhookCall{done: make(chan struct{})}
	c.inFlight[key] = call
	c.mu.Unlock()

	wh, err := fetchOrCreateWebhook(client, channelID)

	c.mu.Lock()
	if c.inFlight[key] == call {
		delete(c.inFlight, key)
		if err == nil {
			c.entries[key] = wh
		}
	}
	c.mu.Unlock()

	call.webhook = wh
	call.err = err
	close(call.done)

	return wh, err
}

func fetchOrCreateWebhook(client *bot.Client, channelID snowflake.ID) (discord.IncomingWebhook, error) {
	webhooks, err := client.Rest.GetWebhooks(channelID)
	if err != nil {
		return discord.IncomingWebhook{}, err
	}

	for _, webhook := range webhooks {
		if webhook.Type() == discord.WebhookTypeIncoming {
			if incoming, ok := webhook.(discord.IncomingWebhook); ok && incoming.User.ID == client.ApplicationID {
				return incoming, nil
			}
		}
	}

	webhook, err := client.Rest.CreateWebhook(channelID, discord.WebhookCreate{
		Name:   WebhookDefaultName,
		Avatar: WebhookDefaultAvatar,
	})
	if err != nil {
		return discord.IncomingWebhook{}, err
	}
	return *webhook, nil
}

func isStaleWebhookError(err error) bool {
	var restErr *rest.Error
	if !errors.As(err, &restErr) || restErr == nil {
		return false
	}
	switch restErr.Code {
	case rest.JSONErrorCodeUnknownWebhook, rest.JSONErrorCodeInvalidWebhookToken:
		return true
	}
	if restErr.Code == 0 && restErr.Response != nil {
		return restErr.Response.StatusCode == http.StatusNotFound || restErr.Response.StatusCode == http.StatusUnauthorized
	}
	return false
}

type Messenger interface {
	Send(message MessageBuilder) (*discord.Message, error)
	Update(target snowflake.ID, message MessageBuilder) (*discord.Message, error)
	Delete(message snowflake.ID) error
}

type WebhookMessenger interface {
	Messenger
	Webhook() discord.Webhook
	SendWebhook(message MessageBuilder, username, avatarURL, threadName string) (*discord.Message, error)
}

type WebhookManager interface {
	GetMessenger(channel discord.Channel) (WebhookMessenger, error)
	GetWebhook(channel discord.Channel) (discord.Webhook, error)
}

func NewWebhookManager(client *bot.Client, logger *slog.Logger) WebhookManager {
	return &webhookManagerImpl{
		client: client,
		logger: logger,
	}
}

type webhookManagerImpl struct {
	client *bot.Client
	logger *slog.Logger
}

func isThread(t discord.ChannelType) bool {
	return t == discord.ChannelTypeGuildNewsThread || t == discord.ChannelTypeGuildPublicThread || t == discord.ChannelTypeGuildPrivateThread
}

func (w *webhookManagerImpl) GetMessenger(channel discord.Channel) (WebhookMessenger, error) {
	if channel.Type() == discord.ChannelTypeDM || channel.Type() == discord.ChannelTypeGroupDM {
		return nil, ErrUnsupportedType
	}

	if isThread(channel.Type()) {
		var c discord.GuildThread
	interaction:
		switch ch := channel.(type) {
		case discord.GuildThread:
			c = ch
		case discord.MessageThread:
			c = ch.GuildThread
		case discord.InteractionChannel:
			channel = ch.MessageChannel
			goto interaction
		default:
			return nil, ErrUnsupportedType
		}
		return NewThreadWebhookMessenger(w.client, *c.ParentID(), c.ID())
	}

	return NewChannelWebhookMessenger(w.client, channel.ID())
}

func (w *webhookManagerImpl) GetWebhook(channel discord.Channel) (discord.Webhook, error) {
	m, err := w.GetMessenger(channel)
	if err != nil {
		return nil, err
	}
	return m.Webhook(), nil
}

func NewChannelWebhookMessenger(client *bot.Client, channelID snowflake.ID) (WebhookMessenger, error) {
	webhook, err := defaultWebhookCache.getOrFetch(client, channelID)
	if err != nil {
		return nil, err
	}
	return &channelWebhookMessenger{channelID: channelID, webhook: webhook, client: client}, nil
}

type channelWebhookMessenger struct {
	mu        sync.RWMutex
	channelID snowflake.ID
	webhook   discord.IncomingWebhook
	client    *bot.Client
}

func (c *channelWebhookMessenger) currentWebhook() discord.IncomingWebhook {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.webhook
}

func (c *channelWebhookMessenger) refreshWebhook(stale discord.IncomingWebhook) (discord.IncomingWebhook, error) {
	defaultWebhookCache.invalidateIfMatch(webhookCacheKey{
		applicationID: c.client.ApplicationID,
		channelID:     c.channelID,
	}, stale)

	wh, err := defaultWebhookCache.getOrFetch(c.client, c.channelID)
	if err != nil {
		return discord.IncomingWebhook{}, err
	}

	c.mu.Lock()
	c.webhook = wh
	c.mu.Unlock()
	return wh, nil
}

func (c *channelWebhookMessenger) SendWebhook(message MessageBuilder, username, avatarURL, threadName string) (*discord.Message, error) {
	create := message.BuildWebhookCreate(username, avatarURL, threadName)
	params := rest.CreateWebhookMessageParams{
		Wait:           true,
		WithComponents: create.Flags.Has(discord.MessageFlagIsComponentsV2),
	}
	wh := c.currentWebhook()
	msg, err := c.client.Rest.CreateWebhookMessage(wh.ID(), wh.Token, create, params)
	if err != nil && isStaleWebhookError(err) {
		wh, refreshErr := c.refreshWebhook(wh)
		if refreshErr != nil {
			return nil, refreshErr
		}
		return c.client.Rest.CreateWebhookMessage(wh.ID(), wh.Token, create, params)
	}
	return msg, err
}

func (c *channelWebhookMessenger) Webhook() discord.Webhook {
	return c.currentWebhook()
}

func (c *channelWebhookMessenger) Send(message MessageBuilder) (*discord.Message, error) {
	return c.SendWebhook(message, "", "", "")
}

func (c *channelWebhookMessenger) Update(target snowflake.ID, message MessageBuilder) (*discord.Message, error) {
	update := message.BuildWebhookUpdate()
	params := rest.UpdateWebhookMessageParams{
		WithComponents: update.Flags != nil && update.Flags.Has(discord.MessageFlagIsComponentsV2),
	}
	wh := c.currentWebhook()
	msg, err := c.client.Rest.UpdateWebhookMessage(wh.ID(), wh.Token, target, update, params)
	if err != nil && isStaleWebhookError(err) {
		wh, refreshErr := c.refreshWebhook(wh)
		if refreshErr != nil {
			return nil, refreshErr
		}
		return c.client.Rest.UpdateWebhookMessage(wh.ID(), wh.Token, target, update, params)
	}
	return msg, err
}

func (c *channelWebhookMessenger) Delete(message snowflake.ID) error {
	wh := c.currentWebhook()
	err := c.client.Rest.DeleteWebhookMessage(wh.ID(), wh.Token, message, 0)
	if err != nil && isStaleWebhookError(err) {
		wh, refreshErr := c.refreshWebhook(wh)
		if refreshErr != nil {
			return refreshErr
		}
		return c.client.Rest.DeleteWebhookMessage(wh.ID(), wh.Token, message, 0)
	}
	return err
}

func NewThreadWebhookMessenger(client *bot.Client, parentID, threadID snowflake.ID) (WebhookMessenger, error) {
	webhook, err := defaultWebhookCache.getOrFetch(client, parentID)
	if err != nil {
		return nil, err
	}
	return &threadWebhookMessenger{channelID: parentID, threadID: threadID, webhook: webhook, client: client}, nil
}

type threadWebhookMessenger struct {
	mu        sync.RWMutex
	channelID snowflake.ID
	threadID  snowflake.ID
	webhook   discord.IncomingWebhook
	client    *bot.Client
}

func (t *threadWebhookMessenger) currentWebhook() discord.IncomingWebhook {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.webhook
}

func (t *threadWebhookMessenger) refreshWebhook(stale discord.IncomingWebhook) (discord.IncomingWebhook, error) {
	defaultWebhookCache.invalidateIfMatch(webhookCacheKey{
		applicationID: t.client.ApplicationID,
		channelID:     t.channelID,
	}, stale)

	wh, err := defaultWebhookCache.getOrFetch(t.client, t.channelID)
	if err != nil {
		return discord.IncomingWebhook{}, err
	}

	t.mu.Lock()
	t.webhook = wh
	t.mu.Unlock()
	return wh, nil
}

func (t *threadWebhookMessenger) SendWebhook(message MessageBuilder, username, avatarURL, threadName string) (*discord.Message, error) {
	create := message.BuildWebhookCreate(username, avatarURL, threadName)
	params := rest.CreateWebhookMessageParams{
		Wait:           true,
		ThreadID:       t.threadID,
		WithComponents: create.Flags.Has(discord.MessageFlagIsComponentsV2),
	}
	wh := t.currentWebhook()
	msg, err := t.client.Rest.CreateWebhookMessage(wh.ID(), wh.Token, create, params)
	if err != nil && isStaleWebhookError(err) {
		wh, refreshErr := t.refreshWebhook(wh)
		if refreshErr != nil {
			return nil, refreshErr
		}
		return t.client.Rest.CreateWebhookMessage(wh.ID(), wh.Token, create, params)
	}
	return msg, err
}

func (t *threadWebhookMessenger) Webhook() discord.Webhook {
	return t.currentWebhook()
}

func (t *threadWebhookMessenger) Send(message MessageBuilder) (*discord.Message, error) {
	return t.SendWebhook(message, "", "", "")
}

func (t *threadWebhookMessenger) Update(target snowflake.ID, message MessageBuilder) (*discord.Message, error) {
	update := message.BuildWebhookUpdate()
	params := rest.UpdateWebhookMessageParams{
		ThreadID:       t.threadID,
		WithComponents: update.Flags != nil && update.Flags.Has(discord.MessageFlagIsComponentsV2),
	}
	wh := t.currentWebhook()
	msg, err := t.client.Rest.UpdateWebhookMessage(wh.ID(), wh.Token, target, update, params)
	if err != nil && isStaleWebhookError(err) {
		wh, refreshErr := t.refreshWebhook(wh)
		if refreshErr != nil {
			return nil, refreshErr
		}
		return t.client.Rest.UpdateWebhookMessage(wh.ID(), wh.Token, target, update, params)
	}
	return msg, err
}

func (t *threadWebhookMessenger) Delete(message snowflake.ID) error {
	wh := t.currentWebhook()
	err := t.client.Rest.DeleteWebhookMessage(wh.ID(), wh.Token, message, t.threadID)
	if err != nil && isStaleWebhookError(err) {
		wh, refreshErr := t.refreshWebhook(wh)
		if refreshErr != nil {
			return refreshErr
		}
		return t.client.Rest.DeleteWebhookMessage(wh.ID(), wh.Token, message, t.threadID)
	}
	return err
}

func GetWebhookMessenger(client *bot.Client, channel discord.Channel) (WebhookMessenger, error) {
	wm := NewWebhookManager(client, slog.Default())
	return wm.GetMessenger(channel)
}
