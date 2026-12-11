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

package debug_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/commands/debug"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/internal/i18n"
)

type recordedREST struct {
	mu          sync.Mutex
	leaveGuilds []string
}

func (r *recordedREST) recordLeave(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.leaveGuilds = append(r.leaveGuilds, path)
}

func (r *recordedREST) leaves() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.leaveGuilds))
	copy(out, r.leaveGuilds)
	return out
}

func newTestClientAndServer(t *testing.T) (*bot.Client, *recordedREST) {
	t.Helper()
	rec := &recordedREST{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/users/@me/guilds/"):
			rec.recordLeave(r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/commands"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)

	client := &bot.Client{
		ApplicationID: snowflake.ID(999000),
		Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithURL(srv.URL), rest.WithHTTPClient(srv.Client()))),
	}
	client.EventManager = bot.NewEventManager(client)
	return client, rec
}

func makeDebugInteraction(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	userID snowflake.ID,
	memberPerms discord.Permissions,
	group string,
	sub string,
	options []map[string]any,
) (*events.InteractionCreate, *bool, *discord.MessageCreate) {
	t.Helper()

	subOpt := map[string]any{
		"type": 1,
		"name": sub,
	}
	if len(options) > 0 {
		subOpt["options"] = options
	}

	payload := map[string]any{
		"type":           2,
		"id":             "1001",
		"application_id": "999000",
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"data": map[string]any{
			"type": 1,
			"id":   "12345",
			"name": "debug",
			"options": []map[string]any{
				{
					"type":    2,
					"name":    group,
					"options": []map[string]any{subOpt},
				},
			},
		},
		"member": map[string]any{
			"permissions": fmt.Sprintf("%d", memberPerms),
			"user": map[string]any{
				"id":       userID.String(),
				"username": "tester",
			},
		},
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("failed to marshal interaction: %v", err)
	}
	interaction, err := discord.UnmarshalInteraction(raw)
	if err != nil {
		t.Fatalf("failed to unmarshal interaction: %v", err)
	}

	var responded bool
	var msg discord.MessageCreate
	event := &events.InteractionCreate{
		GenericEvent: events.NewGenericEvent(client, 0, 0),
		Interaction:  interaction,
		Respond: func(responseType discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
			responded = true
			if mc, ok := data.(discord.MessageCreate); ok {
				msg = mc
			}
			return nil
		},
	}
	return event, &responded, &msg
}

func TestDebugCommands_RejectUnauthorizedUsers(t *testing.T) {
	authorizedDebugUser := snowflake.ID(10001)
	unauthorizedAdmin := snowflake.ID(20002)
	debugGuildID := snowflake.ID(30001)
	operatorGuildID := snowflake.ID(40001)

	tests := []struct {
		name       string
		debugUsers []snowflake.ID
		guildID    snowflake.ID
		group      string
		sub        string
		options    []map[string]any
	}{
		{
			name:       "guild leave denied for admin in operator guild",
			debugUsers: []snowflake.ID{authorizedDebugUser},
			guildID:    operatorGuildID,
			group:      "guild",
			sub:        "leave",
			options:    []map[string]any{{"type": 3, "name": "guild", "value": "123456789012345678"}},
		},
		{
			name:       "guild leave denied for admin in debug guild",
			debugUsers: []snowflake.ID{authorizedDebugUser},
			guildID:    debugGuildID,
			group:      "guild",
			sub:        "leave",
			options:    []map[string]any{{"type": 3, "name": "guild", "value": "123456789012345678"}},
		},
		{
			name:       "translate reload denied for unauthorized admin",
			debugUsers: []snowflake.ID{authorizedDebugUser},
			guildID:    operatorGuildID,
			group:      "translate",
			sub:        "reload",
		},
		{
			name:       "translate get denied for unauthorized admin",
			debugUsers: []snowflake.ID{authorizedDebugUser},
			guildID:    operatorGuildID,
			group:      "translate",
			sub:        "get",
			options: []map[string]any{
				{"type": 3, "name": "key", "value": "errors.invalid.permission"},
				{"type": 3, "name": "locale", "value": "en-US"},
			},
		},
		{
			name:       "empty DebugUsers fails closed on guild leave",
			debugUsers: nil,
			guildID:    debugGuildID,
			group:      "guild",
			sub:        "leave",
			options:    []map[string]any{{"type": 3, "name": "guild", "value": "123456789012345678"}},
		},
		{
			name:       "empty DebugUsers fails closed on translate reload",
			debugUsers: nil,
			guildID:    debugGuildID,
			group:      "translate",
			sub:        "reload",
		},
		{
			name:       "empty DebugUsers fails closed on translate get",
			debugUsers: nil,
			guildID:    debugGuildID,
			group:      "translate",
			sub:        "get",
			options: []map[string]any{
				{"type": 3, "name": "key", "value": "errors.invalid.permission"},
				{"type": 3, "name": "locale", "value": "en-US"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, rec := newTestClientAndServer(t)
			conf := components.Config{
				LocaleDir: "../../../locales",
				Debug: components.ConfigDebug{
					DebugUsers:  tc.debugUsers,
					DebugGuilds: []snowflake.ID{debugGuildID},
				},
				BBS: components.ConfigBBS{
					Operators:      []snowflake.ID{authorizedDebugUser},
					OperatorGuilds: []snowflake.ID{operatorGuildID},
				},
			}
			c := components.New(context.Background(), conf, nil)
			c.AddCommand(debug.Command(c))
			if err := c.Initialize(client); err != nil {
				t.Fatalf("Initialize failed: %v", err)
			}

			event, responded, msg := makeDebugInteraction(
				t,
				client,
				tc.guildID,
				unauthorizedAdmin,
				discord.PermissionAdministrator,
				tc.group,
				tc.sub,
				tc.options,
			)

			c.OnEvent()(event)

			if !*responded {
				t.Fatalf("expected ephemeral denial response, got no response")
			}
			if !msg.Flags.Has(discord.MessageFlagEphemeral) {
				t.Errorf("expected ephemeral flag on denial response, got flags=%v", msg.Flags)
			}
			if len(msg.Embeds) == 0 {
				t.Errorf("expected permission error embed in denial response")
			}
			if msg.Content == "OK" {
				t.Errorf("expected denial response, got OK")
			}
			if leaves := rec.leaves(); len(leaves) != 0 {
				t.Errorf("expected zero LeaveGuild REST calls, got %v", leaves)
			}
		})
	}
}

func TestDebugCommands_AuthorizedDebugUserSucceeds(t *testing.T) {
	authorizedDebugUser := snowflake.ID(10001)
	debugGuildID := snowflake.ID(30001)

	localeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localeDir, "en-US.yml"), []byte("locale: en-US\nstrings:\n  test.greeting: \"hello world\"\n"), 0o600); err != nil {
		t.Fatalf("failed to write test locale file: %v", err)
	}
	if err := i18n.LoadLocales(localeDir); err != nil {
		t.Fatalf("failed to load test locales: %v", err)
	}

	client, rec := newTestClientAndServer(t)
	conf := components.Config{
		LocaleDir: localeDir,
		Debug: components.ConfigDebug{
			DebugUsers:  []snowflake.ID{authorizedDebugUser},
			DebugGuilds: []snowflake.ID{debugGuildID},
		},
	}
	c := components.New(context.Background(), conf, nil)
	c.AddCommand(debug.Command(c))
	if err := c.Initialize(client); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	t.Run("guild leave succeeds", func(t *testing.T) {
		targetGuild := "123456789012345678"
		event, responded, msg := makeDebugInteraction(
			t,
			client,
			debugGuildID,
			authorizedDebugUser,
			0,
			"guild",
			"leave",
			[]map[string]any{{"type": 3, "name": "guild", "value": targetGuild}},
		)

		c.OnEvent()(event)

		if !*responded {
			t.Fatalf("expected response")
		}
		if msg.Content != "OK" {
			t.Errorf("expected content 'OK', got %q", msg.Content)
		}
		leaves := rec.leaves()
		if len(leaves) != 1 || !strings.HasSuffix(leaves[0], "/users/@me/guilds/"+targetGuild) {
			t.Errorf("expected LeaveGuild call for %s, got %v", targetGuild, leaves)
		}
	})

	t.Run("translate get succeeds", func(t *testing.T) {
		event, responded, msg := makeDebugInteraction(
			t,
			client,
			debugGuildID,
			authorizedDebugUser,
			0,
			"translate",
			"get",
			[]map[string]any{
				{"type": 3, "name": "key", "value": "test.greeting"},
				{"type": 3, "name": "locale", "value": "en-US"},
			},
		)

		c.OnEvent()(event)

		if !*responded {
			t.Fatalf("expected response")
		}
		if msg.Content != "hello world" {
			t.Errorf("expected content 'hello world', got %q", msg.Content)
		}
	})

	t.Run("translate reload succeeds", func(t *testing.T) {
		event, responded, msg := makeDebugInteraction(
			t,
			client,
			debugGuildID,
			authorizedDebugUser,
			0,
			"translate",
			"reload",
			nil,
		)

		c.OnEvent()(event)

		if !*responded {
			t.Fatalf("expected response")
		}
		if msg.Content != "OK" {
			t.Errorf("expected content 'OK', got %q", msg.Content)
		}
	})
}

func TestDebugGuildLeave_InvalidGuildIDReturnsEphemeralErrorWithoutPanic(t *testing.T) {
	authorizedDebugUser := snowflake.ID(10001)
	debugGuildID := snowflake.ID(30001)

	invalidInputs := []string{
		"not-a-snowflake",
		"",
		"0",
		"-12345",
	}

	for _, input := range invalidInputs {
		t.Run(fmt.Sprintf("guild=%q", input), func(t *testing.T) {
			client, rec := newTestClientAndServer(t)
			conf := components.Config{
				Debug: components.ConfigDebug{
					DebugUsers:  []snowflake.ID{authorizedDebugUser},
					DebugGuilds: []snowflake.ID{debugGuildID},
				},
			}
			c := components.New(context.Background(), conf, nil)
			c.AddCommand(debug.Command(c))
			if err := c.Initialize(client); err != nil {
				t.Fatalf("Initialize failed: %v", err)
			}

			event, responded, msg := makeDebugInteraction(
				t,
				client,
				debugGuildID,
				authorizedDebugUser,
				discord.PermissionAdministrator,
				"guild",
				"leave",
				[]map[string]any{{"type": 3, "name": "guild", "value": input}},
			)

			// Must not panic.
			c.OnEvent()(event)

			if !*responded {
				t.Fatalf("expected validation error response for input %q", input)
			}
			if !msg.Flags.Has(discord.MessageFlagEphemeral) {
				t.Errorf("expected ephemeral flag on validation error, got flags=%v", msg.Flags)
			}
			if msg.Content == "" || msg.Content == "OK" {
				t.Errorf("expected validation error message, got %q", msg.Content)
			}
			if leaves := rec.leaves(); len(leaves) != 0 {
				t.Errorf("expected zero LeaveGuild REST calls, got %v", leaves)
			}
		})
	}
}
