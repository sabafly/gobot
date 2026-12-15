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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/i18n"
)

func loadTestLocales(t *testing.T) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
}

func makeSelectMenuUseEvent(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	placeID uuid.UUID,
	userID snowflake.ID,
	memberRoleIDs []snowflake.ID,
	selectedRoleIDs []snowflake.ID,
) (*events.ComponentInteractionCreate, *discord.InteractionResponseData) {
	t.Helper()

	roleStrings := make([]string, len(memberRoleIDs))
	for i, id := range memberRoleIDs {
		roleStrings[i] = id.String()
	}
	values := make([]string, len(selectedRoleIDs))
	for i, id := range selectedRoleIDs {
		values[i] = id.String()
	}

	payload, err := json.Marshal(map[string]any{
		"id":             "7000001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeComponent),
		"token":          "select-menu-token",
		"version":        1,
		"locale":         "en-US",
		"guild_id":       guildID.String(),
		"channel": map[string]any{
			"id":   "7000002",
			"type": 0,
		},
		"message": map[string]any{
			"id":         "7000003",
			"channel_id": "7000002",
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       userID.String(),
				"username": "member",
			},
			"roles": roleStrings,
		},
		"data": map[string]any{
			"custom_id":      fmt.Sprintf("role:panel_use:select_menu:%s", placeID.String()),
			"component_type": int(discord.ComponentTypeStringSelectMenu),
			"values":         values,
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var ci discord.ComponentInteraction
	if err := json.Unmarshal(payload, &ci); err != nil {
		t.Fatalf("unmarshal component interaction: %v", err)
	}

	var respData discord.InteractionResponseData
	ev := &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(client, 0, 0),
		ComponentInteraction: ci,
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			respData = data
			return nil
		},
	}
	return ev, &respData
}

func makeDeletePanelCommandEvent(
	t *testing.T,
	client *bot.Client,
	guildID snowflake.ID,
	callerID snowflake.ID,
	panelID uuid.UUID,
) (*events.ApplicationCommandInteractionCreate, *discord.InteractionResponseData) {
	t.Helper()

	payload, err := json.Marshal(map[string]any{
		"id":             "7100001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "delete-panel-token",
		"version":        1,
		"locale":         "en-US",
		"guild_id":       guildID.String(),
		"channel": map[string]any{
			"id":   "7100002",
			"type": 0,
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       callerID.String(),
				"username": "mod",
			},
			"roles":       []string{},
			"permissions": strconv.FormatInt(int64(discord.PermissionManageRoles), 10),
		},
		"data": map[string]any{
			"id":   "7100003",
			"name": "role",
			"type": int(discord.ApplicationCommandTypeSlash),
			"options": []map[string]any{
				{
					"name": "panel",
					"type": int(discord.ApplicationCommandOptionTypeSubCommandGroup),
					"options": []map[string]any{
						{
							"name": "delete",
							"type": int(discord.ApplicationCommandOptionTypeSubCommand),
							"options": []map[string]any{
								{
									"name":  "panel",
									"type":  int(discord.ApplicationCommandOptionTypeString),
									"value": panelID.String(),
								},
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal command interaction: %v", err)
	}

	var respData discord.InteractionResponseData
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			respData = data
			return nil
		},
	}
	return ev, &respData
}

func TestRolePanelSelectMenu_AddsAndRemovesOwnedRolesOnly(t *testing.T) {
	loadTestLocales(t)
	c, gdb := setupRoleTestDB(t)

	guildID := snowflake.ID(70100)
	botID := snowflake.ID(70101)
	userID := snowflake.ID(70102)
	roleUnchanged := snowflake.ID(70201)
	roleAdd := snowflake.ID(70202)
	roleRemove := snowflake.ID(70203)
	roleUnownedUnselected := snowflake.ID(70204)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "SelectGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	panel := models.RolePanel{ID: uuid.New(), Name: "Color Roles", GuildID: guildID}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	place := models.RolePanelPlaced{
		ID:          uuid.New(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(7000002),
		RolePanelID: panel.ID,
		Name:        "Color Roles",
		Type:        RolePanelPlacedTypeSelectMenu,
		Roles: []models.Role{
			{ID: roleUnchanged, Name: "Unchanged"},
			{ID: roleAdd, Name: "AddMe"},
			{ID: roleRemove, Name: "RemoveMe"},
			{ID: roleUnownedUnselected, Name: "Unowned"},
		},
	}
	if err := gdb.Create(&place).Error; err != nil {
		t.Fatalf("create place: %v", err)
	}

	type roleAPICall struct {
		method string
		path   string
		reason string
	}
	var mu sync.Mutex
	var calls []roleAPICall

	client := newRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reason, _ := url.QueryUnescape(req.Header.Get("X-Audit-Log-Reason"))
		mu.Lock()
		calls = append(calls, roleAPICall{
			method: req.Method,
			path:   req.URL.Path,
			reason: reason,
		})
		mu.Unlock()
		return jsonResponse(http.StatusNoContent, ``), nil
	}))
	for _, rID := range []snowflake.ID{roleUnchanged, roleAdd, roleRemove, roleUnownedUnselected} {
		client.Caches.AddRole(discord.Role{ID: rID, GuildID: guildID, Name: rID.String()})
	}

	ev, respData := makeSelectMenuUseEvent(
		t,
		client,
		guildID,
		place.ID,
		userID,
		[]snowflake.ID{roleUnchanged, roleRemove},
		[]snowflake.ID{roleUnchanged, roleAdd},
	)

	roleCmd := Command(c)
	if err := roleCmd.ComponentHandler()(ev); err != nil {
		t.Fatalf("select_menu handler returned error: %v", err)
	}

	expectedReason := fmt.Sprintf("Role Panel \"%s\" (%s)", place.Name, place.ID)
	expectedAddPath := fmt.Sprintf("/api/v10/guilds/%s/members/%s/roles/%s", guildID, userID, roleAdd)
	expectedRemovePath := fmt.Sprintf("/api/v10/guilds/%s/members/%s/roles/%s", guildID, userID, roleRemove)

	if len(calls) != 2 {
		t.Fatalf("expected exactly 2 role API calls (1 add, 1 remove), got %d: %+v", len(calls), calls)
	}
	if calls[0].method != http.MethodPut || calls[0].path != expectedAddPath {
		t.Fatalf("expected PUT %s, got %s %s", expectedAddPath, calls[0].method, calls[0].path)
	}
	if calls[0].reason != expectedReason {
		t.Fatalf("expected audit log reason %q on add, got %q", expectedReason, calls[0].reason)
	}
	if calls[1].method != http.MethodDelete || calls[1].path != expectedRemovePath {
		t.Fatalf("expected DELETE %s, got %s %s", expectedRemovePath, calls[1].method, calls[1].path)
	}
	if calls[1].reason != expectedReason {
		t.Fatalf("expected audit log reason %q on remove, got %q", expectedReason, calls[1].reason)
	}

	msgCreate, ok := (*respData).(discord.MessageCreate)
	if !ok {
		t.Fatalf("expected MessageCreate response, got %T", *respData)
	}
	if len(msgCreate.Embeds) != 1 {
		t.Fatalf("expected 1 embed, got %d", len(msgCreate.Embeds))
	}
	fields := make(map[string]string, len(msgCreate.Embeds[0].Fields))
	for _, f := range msgCreate.Embeds[0].Fields {
		fields[f.Name] = f.Value
	}
	if !strings.Contains(fields["Added"], discord.RoleMention(roleAdd)) {
		t.Fatalf("expected Added field to contain %s, got %+v", roleAdd, fields)
	}
	if !strings.Contains(fields["Unchanged"], discord.RoleMention(roleUnchanged)) {
		t.Fatalf("expected Unchanged field to contain %s, got %+v", roleUnchanged, fields)
	}
	if !strings.Contains(fields["Removed"], discord.RoleMention(roleRemove)) {
		t.Fatalf("expected Removed field to contain %s, got %+v", roleRemove, fields)
	}
	if _, hasFailed := fields["Failed"]; hasFailed {
		t.Fatalf("expected no Failed field, got %+v", fields)
	}
}

func TestRolePanelSelectMenu_ReportsFailedRoleUpdates(t *testing.T) {
	loadTestLocales(t)
	c, gdb := setupRoleTestDB(t)

	guildID := snowflake.ID(70300)
	botID := snowflake.ID(70301)
	userID := snowflake.ID(70302)
	roleAddOK := snowflake.ID(70401)
	roleAddFail := snowflake.ID(70402)
	roleRemoveOK := snowflake.ID(70403)
	roleRemoveFail := snowflake.ID(70404)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ErrGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	panel := models.RolePanel{ID: uuid.New(), Name: "Err Panel", GuildID: guildID}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	place := models.RolePanelPlaced{
		ID:          uuid.New(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(7000002),
		RolePanelID: panel.ID,
		Name:        "Err Panel",
		Type:        RolePanelPlacedTypeSelectMenu,
		Roles: []models.Role{
			{ID: roleAddOK, Name: "AddOK"},
			{ID: roleAddFail, Name: "AddFail"},
			{ID: roleRemoveOK, Name: "RemoveOK"},
			{ID: roleRemoveFail, Name: "RemoveFail"},
		},
	}
	if err := gdb.Create(&place).Error; err != nil {
		t.Fatalf("create place: %v", err)
	}

	client := newRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/"+roleAddFail.String()) || strings.HasSuffix(req.URL.Path, "/"+roleRemoveFail.String()) {
			return jsonResponse(http.StatusForbidden, `{"message":"Missing Permissions","code":50013}`), nil
		}
		return jsonResponse(http.StatusNoContent, ``), nil
	}))
	for _, rID := range []snowflake.ID{roleAddOK, roleAddFail, roleRemoveOK, roleRemoveFail} {
		client.Caches.AddRole(discord.Role{ID: rID, GuildID: guildID, Name: rID.String()})
	}

	ev, respData := makeSelectMenuUseEvent(
		t,
		client,
		guildID,
		place.ID,
		userID,
		[]snowflake.ID{roleRemoveOK, roleRemoveFail},
		[]snowflake.ID{roleAddOK, roleAddFail},
	)

	roleCmd := Command(c)
	if err := roleCmd.ComponentHandler()(ev); err != nil {
		t.Fatalf("select_menu handler returned error: %v", err)
	}

	msgCreate, ok := (*respData).(discord.MessageCreate)
	if !ok {
		t.Fatalf("expected MessageCreate response, got %T", *respData)
	}
	fields := make(map[string]string, len(msgCreate.Embeds[0].Fields))
	for _, f := range msgCreate.Embeds[0].Fields {
		fields[f.Name] = f.Value
	}
	if !strings.Contains(fields["Added"], discord.RoleMention(roleAddOK)) || strings.Contains(fields["Added"], discord.RoleMention(roleAddFail)) {
		t.Fatalf("unexpected Added field: %q", fields["Added"])
	}
	if !strings.Contains(fields["Removed"], discord.RoleMention(roleRemoveOK)) || strings.Contains(fields["Removed"], discord.RoleMention(roleRemoveFail)) {
		t.Fatalf("unexpected Removed field: %q", fields["Removed"])
	}
	if !strings.Contains(fields["Failed"], discord.RoleMention(roleAddFail)) || !strings.Contains(fields["Failed"], discord.RoleMention(roleRemoveFail)) {
		t.Fatalf("expected Failed field to contain both failed roles, got %q", fields["Failed"])
	}
}

func TestRolePanelReactionAdd_UsesPlacedSnapshotRoles(t *testing.T) {
	loadTestLocales(t)
	c, gdb := setupRoleTestDB(t)

	guildID := snowflake.ID(70500)
	botID := snowflake.ID(70501)
	userID := snowflake.ID(70502)
	channelID := snowflake.ID(70503)
	messageID := snowflake.ID(70504)
	placedRoleID := snowflake.ID(70601)
	updatedParentRoleID := snowflake.ID(70602)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ReactionGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	// Parent panel has been saved with a different role at index 0 (without apply_change).
	panel := models.RolePanel{
		ID:      uuid.New(),
		Name:    "Reaction Panel",
		GuildID: guildID,
		Roles:   []models.Role{{ID: updatedParentRoleID, Name: "NewRole"}},
	}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	// Placed snapshot still shows placedRoleID at index 0.
	place := models.RolePanelPlaced{
		ID:          uuid.New(),
		GuildID:     guildID,
		ChannelID:   channelID,
		MessageID:   &messageID,
		RolePanelID: panel.ID,
		Name:        "Reaction Panel",
		Type:        RolePanelPlacedTypeReaction,
		HideNotice:  true,
		Roles:       []models.Role{{ID: placedRoleID, Name: "OldRole"}},
	}
	if err := gdb.Create(&place).Error; err != nil {
		t.Fatalf("create place: %v", err)
	}

	var addedRolePaths []string
	client := newRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/roles/") {
			addedRolePaths = append(addedRolePaths, req.URL.Path)
		}
		return jsonResponse(http.StatusNoContent, ``), nil
	}))
	client.Caches.AddRole(discord.Role{ID: placedRoleID, GuildID: guildID, Name: "OldRole"})
	client.Caches.AddRole(discord.Role{ID: updatedParentRoleID, GuildID: guildID, Name: "NewRole"})

	ev := &events.GuildMessageReactionAdd{
		GenericGuildMessageReaction: &events.GenericGuildMessageReaction{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			UserID:       userID,
			ChannelID:    channelID,
			MessageID:    messageID,
			GuildID:      guildID,
			Emoji: discord.PartialEmoji{
				Name: new(discordutil.Index2Emoji(0)),
			},
		},
		Member: discord.Member{
			GuildID: guildID,
			User:    discord.User{ID: userID, Username: "reactor"},
			RoleIDs: []snowflake.ID{},
		},
	}

	roleCmd := Command(c)
	if err := roleCmd.OnEvent()(ev); err != nil {
		t.Fatalf("reaction event handler returned error: %v", err)
	}

	expectedPath := fmt.Sprintf("/api/v10/guilds/%s/members/%s/roles/%s", guildID, userID, placedRoleID)
	if len(addedRolePaths) != 1 || addedRolePaths[0] != expectedPath {
		t.Fatalf("expected AddMemberRole for placed snapshot role %s, got calls: %v", expectedPath, addedRolePaths)
	}
}

func TestRolePanelEmojiEdit_MarksEditModifiedAndEnablesSaveButton(t *testing.T) {
	loadTestLocales(t)
	c, gdb := setupRoleTestDB(t)

	guildID := snowflake.ID(70700)
	botID := snowflake.ID(70701)
	userID := snowflake.ID(70702)
	channelID := snowflake.ID(70703)
	messageID := snowflake.ID(70704)
	roleID := snowflake.ID(70801)
	token := "emoji-edit-token"

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "EmojiGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	panel := models.RolePanel{
		ID:      uuid.New(),
		Name:    "Emoji Panel",
		GuildID: guildID,
		Roles:   []models.Role{{ID: roleID, Name: "FireRole"}},
	}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	edit := models.RolePanelEdit{
		ID:           uuid.New(),
		GuildID:      guildID,
		ParentID:     panel.ID,
		ChannelID:    channelID,
		SelectedRole: &roleID,
		EmojiAuthor:  &userID,
		Token:        &token,
		Modified:     false,
	}
	if err := gdb.Create(&edit).Error; err != nil {
		t.Fatalf("create edit: %v", err)
	}

	var updatedInteractionBody []byte
	client := newRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
			updatedInteractionBody, _ = io.ReadAll(req.Body)
			return jsonResponse(http.StatusOK, `{"id":"70709"}`), nil
		}
		return jsonResponse(http.StatusNoContent, ``), nil
	}))

	ev := &events.GuildMessageCreate{
		GenericGuildMessage: &events.GenericGuildMessage{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			MessageID:    messageID,
			Message: discord.Message{
				ID:        messageID,
				ChannelID: channelID,
				Author:    discord.User{ID: userID, Username: "mod"},
				Content:   "🔥",
			},
			ChannelID: channelID,
			GuildID:   guildID,
		},
	}

	roleCmd := Command(c)
	if err := roleCmd.OnEvent()(ev); err != nil {
		t.Fatalf("message create handler returned error: %v", err)
	}

	var editAfter models.RolePanelEdit
	if err := gdb.First(&editAfter, "id = ?", edit.ID).Error; err != nil {
		t.Fatalf("reload edit: %v", err)
	}
	if !editAfter.Modified {
		t.Fatal("expected edit.Modified to be true after setting emoji")
	}
	if editAfter.EmojiAuthor != nil || editAfter.Token != nil {
		t.Fatalf("expected EmojiAuthor and Token to be cleared, got author=%v token=%v", editAfter.EmojiAuthor, editAfter.Token)
	}
	if len(editAfter.Roles) != 1 || editAfter.Roles[0].Emoji == nil || editAfter.Roles[0].Emoji.Name != "🔥" {
		t.Fatalf("expected role emoji to be saved as 🔥, got %+v", editAfter.Roles)
	}

	if len(updatedInteractionBody) == 0 {
		t.Fatal("expected interaction response update request after emoji edit")
	}
	var payload struct {
		Components []struct {
			Components []struct {
				CustomID string `json:"custom_id"`
				Disabled bool   `json:"disabled"`
			} `json:"components"`
		} `json:"components"`
	}
	if err := json.Unmarshal(updatedInteractionBody, &payload); err != nil {
		t.Fatalf("unmarshal updated interaction body: %v", err)
	}
	foundSave := false
	saveCustomID := fmt.Sprintf("role:panel_edit_component:save_change:%s", edit.ID)
	for _, row := range payload.Components {
		for _, comp := range row.Components {
			if comp.CustomID == saveCustomID {
				foundSave = true
				if comp.Disabled {
					t.Fatal("expected save_change button to be enabled after emoji edit")
				}
			}
		}
	}
	if !foundSave {
		t.Fatalf("save_change button %q not found in updated edit message", saveCustomID)
	}
}

func TestRolePanelDelete_DecouplesDiscordCleanupFromTransaction(t *testing.T) {
	loadTestLocales(t)

	for _, tc := range []struct {
		name         string
		firstStatus  int
		firstBody    string
		secondStatus int
		secondBody   string
	}{
		{
			name:         "missing message and missing channel",
			firstStatus:  http.StatusNotFound,
			firstBody:    `{"message":"Unknown Message","code":10008}`,
			secondStatus: http.StatusNotFound,
			secondBody:   `{"message":"Unknown Channel","code":10003}`,
		},
		{
			name:         "unexpected error on one placement still cleans up remaining",
			firstStatus:  http.StatusInternalServerError,
			firstBody:    `{"message":"Internal Server Error"}`,
			secondStatus: http.StatusNoContent,
			secondBody:   ``,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, gdb := setupRoleTestDB(t)

			guildID := snowflake.ID(70900)
			botID := snowflake.ID(70901)
			modID := snowflake.ID(70902)
			ch1 := snowflake.ID(70911)
			msg1 := snowflake.ID(70921)
			ch2 := snowflake.ID(70912)
			msg2 := snowflake.ID(70922)
			ch3 := snowflake.ID(70913)
			msg3 := snowflake.ID(70923)

			if err := gdb.Create(&models.Guild{ID: guildID, Name: "DeleteGuild"}).Error; err != nil {
				t.Fatalf("create guild: %v", err)
			}
			panel := models.RolePanel{
				ID:      uuid.New(),
				Name:    "Panel To Delete",
				GuildID: guildID,
			}
			if err := gdb.Create(&panel).Error; err != nil {
				t.Fatalf("create panel: %v", err)
			}
			edit := models.RolePanelEdit{
				ID:       uuid.New(),
				GuildID:  guildID,
				ParentID: panel.ID,
			}
			if err := gdb.Create(&edit).Error; err != nil {
				t.Fatalf("create edit: %v", err)
			}
			for _, p := range []models.RolePanelPlaced{
				{ID: uuid.New(), GuildID: guildID, RolePanelID: panel.ID, ChannelID: ch1, MessageID: &msg1, Name: panel.Name},
				{ID: uuid.New(), GuildID: guildID, RolePanelID: panel.ID, ChannelID: ch2, MessageID: &msg2, Name: panel.Name},
				{ID: uuid.New(), GuildID: guildID, RolePanelID: panel.ID, ChannelID: ch3, MessageID: &msg3, Name: panel.Name},
			} {
				if err := gdb.Create(&p).Error; err != nil {
					t.Fatalf("create placement: %v", err)
				}
			}

			var deletedPaths []string
			var dbRowsRemainingOnFirstDelete int64 = -1
			client := newRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "/messages/") {
					if dbRowsRemainingOnFirstDelete == -1 {
						gdb.Model(&models.RolePanel{}).Where("id = ?", panel.ID).Count(&dbRowsRemainingOnFirstDelete)
					}
					deletedPaths = append(deletedPaths, req.URL.Path)
					switch {
					case strings.HasSuffix(req.URL.Path, "/"+msg1.String()):
						return jsonResponse(tc.firstStatus, tc.firstBody), nil
					case strings.HasSuffix(req.URL.Path, "/"+msg2.String()):
						return jsonResponse(tc.secondStatus, tc.secondBody), nil
					default:
						return jsonResponse(http.StatusNoContent, ``), nil
					}
				}
				return jsonResponse(http.StatusOK, `{}`), nil
			}))

			ev, respData := makeDeletePanelCommandEvent(t, client, guildID, modID, panel.ID)
			roleCmd := Command(c)
			if err := roleCmd.CommandHandler()(ev); err != nil {
				t.Fatalf("delete command handler returned error: %v", err)
			}

			if dbRowsRemainingOnFirstDelete != 0 {
				t.Fatalf("expected DB transaction to commit deletion before Discord DeleteMessage calls, had %d panel rows remaining", dbRowsRemainingOnFirstDelete)
			}

			var panelCount, editCount, placedCount int64
			gdb.Model(&models.RolePanel{}).Where("id = ?", panel.ID).Count(&panelCount)
			gdb.Model(&models.RolePanelEdit{}).Where("parent_id = ?", panel.ID).Count(&editCount)
			gdb.Model(&models.RolePanelPlaced{}).Where("role_panel_id = ?", panel.ID).Count(&placedCount)
			if panelCount != 0 || editCount != 0 || placedCount != 0 {
				t.Fatalf("expected all DB rows deleted, got panel=%d edit=%d placed=%d", panelCount, editCount, placedCount)
			}

			if len(deletedPaths) != 3 {
				t.Fatalf("expected best-effort deletion of all 3 placed messages, got %d: %v", len(deletedPaths), deletedPaths)
			}

			msgCreate, ok := (*respData).(discord.MessageCreate)
			if !ok {
				t.Fatalf("expected MessageCreate confirmation response, got %T", *respData)
			}
			if len(msgCreate.Embeds) != 1 || !strings.Contains(msgCreate.Embeds[0].Description, panel.Name) {
				t.Fatalf("expected deletion confirmation embed for %q, got %+v", panel.Name, msgCreate.Embeds)
			}
		})
	}
}
