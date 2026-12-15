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

package level

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/xppoint"
)

func assertLevelUpAllowedMentionsPayload(t *testing.T, rawBody []byte, expectedUserID snowflake.ID, expectedContent string) {
	t.Helper()

	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		t.Fatalf("unmarshal captured CreateMessage payload: %v (raw=%s)", err, string(rawBody))
	}

	if gotContent, _ := payload["content"].(string); gotContent != expectedContent {
		t.Fatalf("expected content %q, got %q", expectedContent, gotContent)
	}

	amRaw, exists := payload["allowed_mentions"]
	if !exists || amRaw == nil {
		t.Fatalf("expected non-nil allowed_mentions in payload: %s", string(rawBody))
	}
	amMap, ok := amRaw.(map[string]any)
	if !ok {
		t.Fatalf("expected allowed_mentions object, got %T: %s", amRaw, string(rawBody))
	}

	parseRaw, parseExists := amMap["parse"]
	if !parseExists || parseRaw == nil {
		t.Fatalf("expected allowed_mentions.parse to be an empty array [], got %v (raw=%s)", parseRaw, string(rawBody))
	}
	parseList, ok := parseRaw.([]any)
	if !ok {
		t.Fatalf("expected allowed_mentions.parse to be []any, got %T (raw=%s)", parseRaw, string(rawBody))
	}
	if len(parseList) != 0 {
		t.Fatalf("expected allowed_mentions.parse to be empty, got %v (raw=%s)", parseList, string(rawBody))
	}

	if rolesRaw, ok := amMap["roles"]; ok && rolesRaw != nil {
		rolesList, ok := rolesRaw.([]any)
		if !ok {
			t.Fatalf("expected allowed_mentions.roles to be []any, got %T (raw=%s)", rolesRaw, string(rawBody))
		}
		if len(rolesList) != 0 {
			t.Fatalf("expected allowed_mentions.roles to be empty, got %v (raw=%s)", rolesList, string(rawBody))
		}
	}

	usersRaw, usersExists := amMap["users"]
	if !usersExists || usersRaw == nil {
		t.Fatalf("expected allowed_mentions.users to contain [%s], got %v (raw=%s)", expectedUserID, usersRaw, string(rawBody))
	}
	usersList, ok := usersRaw.([]any)
	if !ok {
		t.Fatalf("expected allowed_mentions.users to be []any, got %T (raw=%s)", usersRaw, string(rawBody))
	}
	gotUsers := make([]string, 0, len(usersList))
	for _, u := range usersList {
		s, ok := u.(string)
		if !ok {
			t.Fatalf("expected string user ID in allowed_mentions.users, got %T", u)
		}
		gotUsers = append(gotUsers, s)
	}
	wantUsers := []string{expectedUserID.String()}
	if !slices.Equal(gotUsers, wantUsers) {
		t.Fatalf("expected allowed_mentions.users = %v, got %v (raw=%s)", wantUsers, gotUsers, string(rawBody))
	}

	if repliedUser, ok := amMap["replied_user"].(bool); ok && repliedUser {
		t.Fatalf("expected allowed_mentions.replied_user to be false, got true (raw=%s)", string(rawBody))
	}
}

func TestLevelUpNotification_RestrictsAllowedMentions_OnEvent(t *testing.T) {
	c, gdb, _ := setupLevelEventTestDB(t)

	guildID := snowflake.ID(92001)
	channelID := snowflake.ID(92002)
	userID := snowflake.ID(30001)
	maliciousDisplayName := "@everyone @here <@&99999> <@88888>"

	g := &models.Guild{
		ID:             guildID,
		Name:           "MentionTestGuild",
		LevelUpMessage: "Congrats {username} ({user}) on reaching level {after_level}!",
	}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	syncedAt := time.Now().Add(-time.Hour)
	m := &models.Member{
		GuildID:        guildID,
		UserID:         userID,
		XP:             xppoint.XP(165), // L1 = 175 XP; eventHandler grants 15..30 XP
		LastXP:         time.Now().Add(-10 * time.Minute),
		SearchSyncedAt: &syncedAt,
	}
	if err := gdb.Create(m).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	var mu sync.Mutex
	var capturedBodies [][]byte

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages") {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
			}
			mu.Lock()
			capturedBodies = append(capturedBodies, body)
			mu.Unlock()
			return jsonResponse(http.StatusOK, `{"id":"1"}`), nil
		}
		return jsonResponse(http.StatusOK, `{}`), nil
	}))
	client.Caches.AddChannel(newTestGuildTextChannel(t, guildID, channelID))

	globalName := maliciousDisplayName
	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			MessageID:    snowflake.ID(92003),
			Message: discord.Message{
				ID:        snowflake.ID(92003),
				ChannelID: channelID,
				GuildID:   &guildID,
				Type:      discord.MessageTypeDefault,
				Content:   "hello level up",
				Author: discord.User{
					ID:         userID,
					Username:   "safe_username",
					GlobalName: &globalName,
				},
			},
			ChannelID: channelID,
			GuildID:   guildID,
		},
	}

	if err := Command(c).OnEvent()(ev); err != nil {
		t.Fatalf("Command(c).OnEvent() failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 1 {
		t.Fatalf("expected 1 CreateMessage request, got %d", len(capturedBodies))
	}

	expectedContent := "Congrats " + maliciousDisplayName + " (" + discord.UserMention(userID) + ") on reaching level 1!"
	assertLevelUpAllowedMentionsPayload(t, capturedBodies[0], userID, expectedContent)
}

func TestAddXp_RestrictsAllowedMentions_Direct(t *testing.T) {
	_, gdb := setupLevelTestDB(t)

	guildID := snowflake.ID(93001)
	channelID := snowflake.ID(93002)
	userID := snowflake.ID(30002)
	maliciousUsername := "@everyone <@&77777>"

	g := &models.Guild{
		ID:             guildID,
		Name:           "TransferMentionGuild",
		LevelUpMessage: "@everyone <@&12345> {username} leveled up from {before_level} to {after_level}!",
	}
	if err := gdb.Create(g).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	if err := gdb.Create(&models.User{ID: userID}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	m := &models.Member{
		GuildID: guildID,
		UserID:  userID,
		XP:      xppoint.XP(165),
	}
	if err := gdb.Create(m).Error; err != nil {
		t.Fatalf("create member: %v", err)
	}

	var mu sync.Mutex
	var capturedBodies [][]byte

	client := newMockRestClient(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/messages") {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
			}
			mu.Lock()
			capturedBodies = append(capturedBodies, body)
			mu.Unlock()
			return jsonResponse(http.StatusOK, `{"id":"2"}`), nil
		}
		return jsonResponse(http.StatusOK, `{}`), nil
	}))

	if _, err := addXp(context.Background(), 20, client, m, g, channelID, maliciousUsername, true, gdb); err != nil {
		t.Fatalf("addXp failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 1 {
		t.Fatalf("expected 1 CreateMessage request, got %d", len(capturedBodies))
	}

	expectedContent := "@everyone <@&12345> " + maliciousUsername + " leveled up from 0 to 1!"
	assertLevelUpAllowedMentionsPayload(t, capturedBodies[0], userID, expectedContent)
}
