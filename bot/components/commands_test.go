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

package components_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
)

func TestSyncCommands_ScopesDebugToDebugGuilds(t *testing.T) {
	debugGuild := snowflake.ID(111111)
	operatorGuild := snowflake.ID(222222)
	sharedGuild := snowflake.ID(333333)

	makeDebugCmd := func(c *components.Components) components.Command {
		return (&generic.Command{
			Namespace: "debug",
			Private:   true,
			CommandCreate: []discord.ApplicationCommandCreate{
				discord.SlashCommandCreate{Name: "debug", Description: "debug"},
			},
		}).SetComponent(c)
	}
	makeBBSAdminCmd := func(c *components.Components) components.Command {
		return (&generic.Command{
			Namespace: "bbs-admin",
			Private:   true,
			CommandCreate: []discord.ApplicationCommandCreate{
				discord.SlashCommandCreate{Name: "bbs-admin", Description: "bbs admin"},
			},
		}).SetComponent(c)
	}
	makePublicCmd := func(c *components.Components) components.Command {
		return (&generic.Command{
			Namespace: "ping",
			Private:   false,
			CommandCreate: []discord.ApplicationCommandCreate{
				discord.SlashCommandCreate{Name: "ping", Description: "ping"},
			},
		}).SetComponent(c)
	}

	type commandPayload struct {
		Name string `json:"name"`
	}

	tests := []struct {
		name           string
		debugGuilds    []snowflake.ID
		operatorGuilds []snowflake.ID
		wantPerGuild   map[snowflake.ID][]string
	}{
		{
			name:           "distinct debug and operator guilds",
			debugGuilds:    []snowflake.ID{debugGuild},
			operatorGuilds: []snowflake.ID{operatorGuild},
			wantPerGuild: map[snowflake.ID][]string{
				debugGuild:    {"bbs-admin", "debug"},
				operatorGuild: {"bbs-admin"},
			},
		},
		{
			name:           "empty debug guilds skips debug on operator guilds",
			debugGuilds:    nil,
			operatorGuilds: []snowflake.ID{operatorGuild},
			wantPerGuild: map[snowflake.ID][]string{
				operatorGuild: {"bbs-admin"},
			},
		},
		{
			name:           "overlapping guild registers once with both",
			debugGuilds:    []snowflake.ID{sharedGuild},
			operatorGuilds: []snowflake.ID{sharedGuild, operatorGuild},
			wantPerGuild: map[snowflake.ID][]string{
				sharedGuild:   {"bbs-admin", "debug"},
				operatorGuild: {"bbs-admin"},
			},
		},
		{
			name:           "empty debug and operator guilds makes no guild calls",
			debugGuilds:    nil,
			operatorGuilds: nil,
			wantPerGuild:   map[snowflake.ID][]string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			guildCalls := make(map[snowflake.ID]int)
			guildCommandNames := make(map[snowflake.ID][]string)
			var globalCommandNames []string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				}
				var cmds []commandPayload
				if err := json.Unmarshal(body, &cmds); err != nil {
					t.Errorf("unmarshal commands (%s): %v", string(body), err)
				}
				names := make([]string, 0, len(cmds))
				for _, cmd := range cmds {
					names = append(names, cmd.Name)
				}
				slices.Sort(names)

				mu.Lock()
				if strings.Contains(r.URL.Path, "/guilds/") {
					parts := strings.Split(r.URL.Path, "/")
					for i, part := range parts {
						if part == "guilds" && i+1 < len(parts) {
							gid, parseErr := snowflake.Parse(parts[i+1])
							if parseErr != nil {
								t.Errorf("parse guild id %q: %v", parts[i+1], parseErr)
							} else {
								guildCalls[gid]++
								guildCommandNames[gid] = names
							}
							break
						}
					}
				} else if strings.HasSuffix(r.URL.Path, "/commands") {
					globalCommandNames = names
				}
				mu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[]`))
			}))
			defer srv.Close()

			client := &bot.Client{
				ApplicationID: snowflake.ID(999000),
				Rest:          rest.New(rest.NewClient("Bot test-token", rest.WithURL(srv.URL), rest.WithHTTPClient(srv.Client()))),
			}

			conf := components.Config{
				Debug: components.ConfigDebug{
					DebugGuilds: tc.debugGuilds,
				},
				BBS: components.ConfigBBS{
					OperatorGuilds: tc.operatorGuilds,
				},
			}
			c := components.New(context.Background(), conf, nil)
			c.AddCommands(makeDebugCmd(c), makeBBSAdminCmd(c), makePublicCmd(c))

			globalCount, privateGuildCount, err := c.SyncCommands(client)
			if err != nil {
				t.Fatalf("SyncCommands failed: %v", err)
			}

			if globalCount != 1 {
				t.Errorf("expected globalCount=1, got %d", globalCount)
			}
			if !slices.Equal(globalCommandNames, []string{"ping"}) {
				t.Errorf("expected global commands [ping], got %v", globalCommandNames)
			}
			if privateGuildCount != len(tc.wantPerGuild) {
				t.Errorf("expected privateGuildCount=%d, got %d", len(tc.wantPerGuild), privateGuildCount)
			}
			if len(guildCommandNames) != len(tc.wantPerGuild) {
				t.Fatalf("expected %d guilds synced, got %d (%v)", len(tc.wantPerGuild), len(guildCommandNames), guildCommandNames)
			}
			for gid, wantNames := range tc.wantPerGuild {
				if guildCalls[gid] != 1 {
					t.Errorf("guild %s: expected 1 SetGuildCommands call, got %d", gid, guildCalls[gid])
				}
				if !slices.Equal(guildCommandNames[gid], wantNames) {
					t.Errorf("guild %s: got commands %v, want %v", gid, guildCommandNames[gid], wantNames)
				}
			}
		})
	}
}
