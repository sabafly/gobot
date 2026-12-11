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
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestClient(botID snowflake.ID, rt http.RoundTripper) *bot.Client {
	var r rest.Rest
	if rt != nil {
		r = rest.New(rest.NewClient("Bot test-token", rest.WithHTTPClient(&http.Client{Transport: rt})))
	}
	c := &bot.Client{
		ApplicationID: botID,
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
		Rest:          r,
	}
	c.Caches.SetSelfUser(discord.OAuth2User{ID: botID})
	return c
}

func TestRoleHierarchyChecker_CanAssign(t *testing.T) {
	guildID := snowflake.ID(1000)
	ownerID := snowflake.ID(2000)
	modUserID := snowflake.ID(2001)
	botID := snowflake.ID(3000)

	everyoneRole := discord.Role{ID: guildID, GuildID: guildID, Name: "@everyone", Position: 0}
	memberRole := discord.Role{ID: snowflake.ID(101), GuildID: guildID, Name: "Member", Position: 2}
	managedRole := discord.Role{ID: snowflake.ID(102), GuildID: guildID, Name: "Managed", Position: 3, Managed: true}
	equalPosLowerIDRole := discord.Role{ID: snowflake.ID(104), GuildID: guildID, Name: "ModPeerLowerID", Position: 5}
	modRole := discord.Role{ID: snowflake.ID(105), GuildID: guildID, Name: "Mod", Position: 5}
	equalPosHigherIDRole := discord.Role{ID: snowflake.ID(106), GuildID: guildID, Name: "ModPeerHigherID", Position: 5}
	adminRole := discord.Role{ID: snowflake.ID(110), GuildID: guildID, Name: "Admin", Position: 10}
	botRole := discord.Role{ID: snowflake.ID(115), GuildID: guildID, Name: "Bot", Position: 15}
	aboveBotRole := discord.Role{ID: snowflake.ID(120), GuildID: guildID, Name: "SuperAdmin", Position: 20}

	client := newTestClient(botID, nil)
	client.Caches.AddGuild(discord.CacheGuild{
		Guild: discord.Guild{ID: guildID, OwnerID: ownerID},
	})
	client.Caches.AddMember(discord.Member{
		GuildID: guildID,
		User:    discord.User{ID: botID},
		RoleIDs: []snowflake.ID{botRole.ID},
	})
	for _, r := range []discord.Role{
		everyoneRole, memberRole, managedRole, equalPosLowerIDRole, modRole, equalPosHigherIDRole, adminRole, botRole, aboveBotRole,
	} {
		client.Caches.AddRole(r)
	}

	modMember := &discord.ResolvedMember{
		Member: discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: modUserID},
			RoleIDs: []snowflake.ID{modRole.ID},
		},
	}
	checker, err := NewRoleHierarchyChecker(client, guildID, modUserID, modMember)
	if err != nil {
		t.Fatalf("NewRoleHierarchyChecker(mod) failed: %v", err)
	}

	modCases := []struct {
		name string
		role discord.Role
		want bool
	}{
		{"lower role allowed", memberRole, true},
		{"higher role rejected", adminRole, false},
		{"equal role same ID rejected", modRole, false},
		{"equal position lower ID rejected", equalPosLowerIDRole, false},
		{"equal position higher ID rejected", equalPosHigherIDRole, false},
		{"managed role rejected", managedRole, false},
		{"everyone role rejected", everyoneRole, false},
		{"bot role rejected", botRole, false},
		{"above bot role rejected", aboveBotRole, false},
	}
	for _, tc := range modCases {
		t.Run("mod/"+tc.name, func(t *testing.T) {
			if got := checker.CanAssign(tc.role); got != tc.want {
				t.Fatalf("CanAssign(%s) = %v, want %v", tc.role.Name, got, tc.want)
			}
		})
	}

	// Non-owner with no roles cannot assign any role.
	noRoleMember := &discord.ResolvedMember{
		Member: discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: snowflake.ID(2002)},
			RoleIDs: nil,
		},
	}
	noRoleChecker, err := NewRoleHierarchyChecker(client, guildID, snowflake.ID(2002), noRoleMember)
	if err != nil {
		t.Fatalf("NewRoleHierarchyChecker(no roles) failed: %v", err)
	}
	if noRoleChecker.CanAssign(memberRole) {
		t.Fatal("expected non-owner with no roles to be rejected")
	}

	// Guild owner bypasses caller hierarchy but is still bound by bot hierarchy, managed, and @everyone.
	ownerMember := &discord.ResolvedMember{
		Member: discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: ownerID},
			RoleIDs: nil,
		},
	}
	ownerChecker, err := NewRoleHierarchyChecker(client, guildID, ownerID, ownerMember)
	if err != nil {
		t.Fatalf("NewRoleHierarchyChecker(owner) failed: %v", err)
	}
	ownerCases := []struct {
		name string
		role discord.Role
		want bool
	}{
		{"lower role allowed", memberRole, true},
		{"admin role below bot allowed", adminRole, true},
		{"managed role rejected", managedRole, false},
		{"everyone role rejected", everyoneRole, false},
		{"bot role rejected", botRole, false},
		{"above bot role rejected", aboveBotRole, false},
	}
	for _, tc := range ownerCases {
		t.Run("owner/"+tc.name, func(t *testing.T) {
			if got := ownerChecker.CanAssign(tc.role); got != tc.want {
				t.Fatalf("CanAssign(%s) = %v, want %v", tc.role.Name, got, tc.want)
			}
		})
	}
}

func TestRoleHierarchyChecker_RestFallbackSingleRolesFetch(t *testing.T) {
	guildID := snowflake.ID(4000)
	ownerID := snowflake.ID(4001)
	modUserID := snowflake.ID(4002)
	botID := snowflake.ID(4003)

	memberRole := discord.Role{ID: snowflake.ID(4101), GuildID: guildID, Name: "Member", Position: 2}
	modRole := discord.Role{ID: snowflake.ID(4105), GuildID: guildID, Name: "Mod", Position: 5}
	adminRole := discord.Role{ID: snowflake.ID(4110), GuildID: guildID, Name: "Admin", Position: 10}
	botRole := discord.Role{ID: snowflake.ID(4115), GuildID: guildID, Name: "Bot", Position: 15}

	var getGuildCalls atomic.Int32
	var getRolesCalls atomic.Int32
	var getSingleRoleCalls atomic.Int32

	rolesJSON, err := json.Marshal([]discord.Role{memberRole, modRole, adminRole, botRole})
	if err != nil {
		t.Fatalf("marshal roles: %v", err)
	}
	guildJSON, err := json.Marshal(map[string]any{
		"id":       guildID.String(),
		"name":     "RestGuild",
		"owner_id": ownerID.String(),
	})
	if err != nil {
		t.Fatalf("marshal guild: %v", err)
	}

	client := newTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/guilds/"+guildID.String()):
			getGuildCalls.Add(1)
			return jsonResponse(http.StatusOK, string(guildJSON)), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/guilds/"+guildID.String()+"/roles"):
			getRolesCalls.Add(1)
			return jsonResponse(http.StatusOK, string(rolesJSON)), nil
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/guilds/"+guildID.String()+"/roles/"):
			getSingleRoleCalls.Add(1)
			return jsonResponse(http.StatusNotFound, `{"message":"unexpected per-role fetch"}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"message":"unexpected"}`), nil
		}
	}))
	// Self member in cache, but guild metadata and roles are NOT cached.
	client.Caches.AddMember(discord.Member{
		GuildID: guildID,
		User:    discord.User{ID: botID},
		RoleIDs: []snowflake.ID{botRole.ID},
	})

	modMember := &discord.ResolvedMember{
		Member: discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: modUserID},
			RoleIDs: []snowflake.ID{modRole.ID},
		},
	}

	checker, err := NewRoleHierarchyChecker(client, guildID, modUserID, modMember)
	if err != nil {
		t.Fatalf("NewRoleHierarchyChecker failed: %v", err)
	}
	if !checker.CanAssign(memberRole) {
		t.Fatal("expected memberRole to be assignable")
	}
	if checker.CanAssign(adminRole) {
		t.Fatal("expected adminRole to be rejected")
	}
	if r, ok := checker.ResolveRole(memberRole.ID); !ok || r.ID != memberRole.ID {
		t.Fatalf("expected ResolveRole to return memberRole, got %v %v", r, ok)
	}
	if getGuildCalls.Load() != 1 {
		t.Fatalf("expected 1 GetGuild call, got %d", getGuildCalls.Load())
	}
	if getRolesCalls.Load() != 1 {
		t.Fatalf("expected 1 GetRoles call, got %d", getRolesCalls.Load())
	}
	if getSingleRoleCalls.Load() != 0 {
		t.Fatalf("expected 0 per-role GetRole calls, got %d", getSingleRoleCalls.Load())
	}
}

func TestRoleHierarchyChecker_FailClosed(t *testing.T) {
	guildID := snowflake.ID(5000)
	ownerID := snowflake.ID(5001)
	modUserID := snowflake.ID(5002)
	botID := snowflake.ID(5003)

	modMember := &discord.ResolvedMember{
		Member: discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: modUserID},
			RoleIDs: []snowflake.ID{snowflake.ID(5105)},
		},
	}

	t.Run("nil client", func(t *testing.T) {
		if _, err := NewRoleHierarchyChecker(nil, guildID, modUserID, modMember); err == nil {
			t.Fatal("expected error for nil client")
		}
	})

	t.Run("nil caller member", func(t *testing.T) {
		client := newTestClient(botID, nil)
		if _, err := NewRoleHierarchyChecker(client, guildID, modUserID, nil); err == nil {
			t.Fatal("expected error for nil caller member")
		}
	})

	t.Run("missing guild metadata fails closed", func(t *testing.T) {
		client := newTestClient(botID, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusInternalServerError, `{"message":"error"}`), nil
		}))
		if _, err := NewRoleHierarchyChecker(client, guildID, modUserID, modMember); err == nil {
			t.Fatal("expected error when guild metadata cannot be resolved")
		}
	})

	t.Run("missing self member fails closed", func(t *testing.T) {
		client := newTestClient(botID, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusNotFound, `{"message":"not found"}`), nil
		}))
		client.Caches.AddGuild(discord.CacheGuild{
			Guild: discord.Guild{ID: guildID, OwnerID: ownerID},
		})
		if _, err := NewRoleHierarchyChecker(client, guildID, modUserID, modMember); err == nil {
			t.Fatal("expected error when self member cannot be resolved")
		}
	})

	t.Run("REST roles fetch failure fails closed", func(t *testing.T) {
		client := newTestClient(botID, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusInternalServerError, `{"message":"error"}`), nil
		}))
		client.Caches.AddGuild(discord.CacheGuild{
			Guild: discord.Guild{ID: guildID, OwnerID: ownerID},
		})
		client.Caches.AddMember(discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: botID},
			RoleIDs: []snowflake.ID{snowflake.ID(5115)},
		})
		if _, err := NewRoleHierarchyChecker(client, guildID, modUserID, modMember); err == nil {
			t.Fatal("expected error when REST GetRoles fails")
		}
	})
}
