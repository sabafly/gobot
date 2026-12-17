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
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/i18n"
)

type interactionResponseCapture struct {
	mu        sync.Mutex
	calls     int
	respType  discord.InteractionResponseType
	respData  discord.InteractionResponseData
	calledAt  time.Time
	onRespond func(discord.InteractionResponseType, discord.InteractionResponseData)
}

func (c *interactionResponseCapture) respond(t discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
	c.mu.Lock()
	c.calls++
	c.respType = t
	c.respData = data
	c.calledAt = time.Now()
	cb := c.onRespond
	c.mu.Unlock()
	if cb != nil {
		cb(t, data)
	}
	return nil
}

func (c *interactionResponseCapture) snapshot() (int, discord.InteractionResponseType, discord.InteractionResponseData, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.respType, c.respData, c.calledAt
}

func newParallelRoleTestClient(botID snowflake.ID, rt http.RoundTripper) *bot.Client {
	if rt == nil {
		rt = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{}`), nil
		})
	}
	client := &bot.Client{
		ApplicationID: botID,
		Caches:        cache.New(cache.WithCaches(cache.FlagsAll)),
		Rest: rest.New(rest.NewClient(
			"Bot test-token",
			rest.WithHTTPClient(&http.Client{Transport: rt}),
			rest.WithRateLimiter(rest.NewNoopRateLimiter()),
		)),
	}
	client.Caches.SetSelfUser(discord.OAuth2User{ID: botID})
	return client
}

type webhookUpdatePayload struct {
	Embeds []discord.Embed `json:"embeds"`
}

func loadTestLocales(t testing.TB) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
}

func makeSelectMenuUseEvent(
	t testing.TB,
	client *bot.Client,
	guildID snowflake.ID,
	placeID uuid.UUID,
	userID snowflake.ID,
	memberRoleIDs []snowflake.ID,
	selectedRoleIDs []snowflake.ID,
) (*events.ComponentInteractionCreate, *interactionResponseCapture) {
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

	capture := &interactionResponseCapture{}
	ev := &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(client, 0, 0),
		ComponentInteraction: ci,
		Respond:              capture.respond,
	}
	return ev, capture
}

func makeDeletePanelCommandEvent(
	t testing.TB,
	client *bot.Client,
	guildID snowflake.ID,
	callerID snowflake.ID,
	panelID uuid.UUID,
) (*events.ApplicationCommandInteractionCreate, *interactionResponseCapture) {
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

	capture := &interactionResponseCapture{}
	ev := &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond:                       capture.respond,
	}
	return ev, capture
}

func makePlaceCreateComponentEvent(
	t testing.TB,
	client *bot.Client,
	guildID snowflake.ID,
	channelID snowflake.ID,
	callerID snowflake.ID,
	placeID uuid.UUID,
) (*events.ComponentInteractionCreate, *interactionResponseCapture) {
	t.Helper()

	payload, err := json.Marshal(map[string]any{
		"id":             "7200001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeComponent),
		"token":          "place-create-token",
		"version":        1,
		"locale":         "en-US",
		"guild_id":       guildID.String(),
		"channel": map[string]any{
			"id":   channelID.String(),
			"type": 0,
		},
		"message": map[string]any{
			"id":         "7200003",
			"channel_id": channelID.String(),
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
			"custom_id":      fmt.Sprintf("role:panel_place_component:create:%s", placeID.String()),
			"component_type": int(discord.ComponentTypeButton),
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var ci discord.ComponentInteraction
	if err := json.Unmarshal(payload, &ci); err != nil {
		t.Fatalf("unmarshal component interaction: %v", err)
	}

	capture := &interactionResponseCapture{}
	ev := &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(client, 0, 0),
		ComponentInteraction: ci,
		Respond:              capture.respond,
	}
	return ev, capture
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
	var updateBody []byte
	var restCalledBeforeDefer bool
	var deferSeen atomic.Bool

	client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			updateBody = body
			mu.Unlock()
			return jsonResponse(http.StatusOK, `{"id":"7000099"}`), nil
		}
		reason, _ := url.QueryUnescape(req.Header.Get("X-Audit-Log-Reason"))
		mu.Lock()
		if !deferSeen.Load() {
			restCalledBeforeDefer = true
		}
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

	ev, capture := makeSelectMenuUseEvent(
		t,
		client,
		guildID,
		place.ID,
		userID,
		[]snowflake.ID{roleUnchanged, roleRemove},
		[]snowflake.ID{roleUnchanged, roleAdd},
	)
	capture.onRespond = func(_ discord.InteractionResponseType, _ discord.InteractionResponseData) {
		deferSeen.Store(true)
	}

	roleCmd := Command(c)
	if err := roleCmd.ComponentHandler()(ev); err != nil {
		t.Fatalf("select_menu handler returned error: %v", err)
	}

	respCalls, respType, respData, _ := capture.snapshot()
	if respCalls != 1 || respType != discord.InteractionResponseTypeDeferredCreateMessage {
		t.Fatalf("expected 1 DeferredCreateMessage response, got calls=%d type=%v", respCalls, respType)
	}
	deferData, ok := respData.(discord.MessageCreate)
	if !ok || !deferData.Flags.Has(discord.MessageFlagEphemeral) {
		t.Fatalf("expected ephemeral deferred response, got %#v", respData)
	}
	if restCalledBeforeDefer {
		t.Fatal("expected DeferCreateMessage to run before role REST calls")
	}

	expectedReason := fmt.Sprintf("Role Panel \"%s\" (%s)", place.Name, place.ID)
	expectedAddPath := fmt.Sprintf("/api/v10/guilds/%s/members/%s/roles/%s", guildID, userID, roleAdd)
	expectedRemovePath := fmt.Sprintf("/api/v10/guilds/%s/members/%s/roles/%s", guildID, userID, roleRemove)

	if len(calls) != 2 {
		t.Fatalf("expected exactly 2 role API calls (1 add, 1 remove), got %d: %+v", len(calls), calls)
	}
	callsByPath := make(map[string]roleAPICall, len(calls))
	for _, call := range calls {
		callsByPath[call.path] = call
	}
	addCall, ok := callsByPath[expectedAddPath]
	if !ok || addCall.method != http.MethodPut {
		t.Fatalf("expected PUT %s, got %+v", expectedAddPath, calls)
	}
	if addCall.reason != expectedReason {
		t.Fatalf("expected audit log reason %q on add, got %q", expectedReason, addCall.reason)
	}
	removeCall, ok := callsByPath[expectedRemovePath]
	if !ok || removeCall.method != http.MethodDelete {
		t.Fatalf("expected DELETE %s, got %+v", expectedRemovePath, calls)
	}
	if removeCall.reason != expectedReason {
		t.Fatalf("expected audit log reason %q on remove, got %q", expectedReason, removeCall.reason)
	}

	if len(updateBody) == 0 {
		t.Fatal("expected UpdateInteractionResponse request")
	}
	var updatePayload webhookUpdatePayload
	if err := json.Unmarshal(updateBody, &updatePayload); err != nil {
		t.Fatalf("unmarshal update payload: %v", err)
	}
	if len(updatePayload.Embeds) != 1 {
		t.Fatalf("expected 1 embed, got %d", len(updatePayload.Embeds))
	}
	fields := make(map[string]string, len(updatePayload.Embeds[0].Fields))
	for _, f := range updatePayload.Embeds[0].Fields {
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

	var mu sync.Mutex
	var updateBody []byte
	var restCalledBeforeDefer bool
	var deferSeen atomic.Bool

	client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			updateBody = body
			mu.Unlock()
			return jsonResponse(http.StatusOK, `{"id":"70309"}`), nil
		}
		if !deferSeen.Load() {
			mu.Lock()
			restCalledBeforeDefer = true
			mu.Unlock()
		}
		if strings.HasSuffix(req.URL.Path, "/"+roleAddFail.String()) || strings.HasSuffix(req.URL.Path, "/"+roleRemoveFail.String()) {
			return jsonResponse(http.StatusForbidden, `{"message":"Missing Permissions","code":50013}`), nil
		}
		return jsonResponse(http.StatusNoContent, ``), nil
	}))
	for _, rID := range []snowflake.ID{roleAddOK, roleAddFail, roleRemoveOK, roleRemoveFail} {
		client.Caches.AddRole(discord.Role{ID: rID, GuildID: guildID, Name: rID.String()})
	}

	ev, capture := makeSelectMenuUseEvent(
		t,
		client,
		guildID,
		place.ID,
		userID,
		[]snowflake.ID{roleRemoveOK, roleRemoveFail},
		[]snowflake.ID{roleAddOK, roleAddFail},
	)
	capture.onRespond = func(_ discord.InteractionResponseType, _ discord.InteractionResponseData) {
		deferSeen.Store(true)
	}

	roleCmd := Command(c)
	if err := roleCmd.ComponentHandler()(ev); err != nil {
		t.Fatalf("select_menu handler returned error: %v", err)
	}

	respCalls, respType, _, _ := capture.snapshot()
	if respCalls != 1 || respType != discord.InteractionResponseTypeDeferredCreateMessage {
		t.Fatalf("expected 1 DeferredCreateMessage response, got calls=%d type=%v", respCalls, respType)
	}
	if restCalledBeforeDefer {
		t.Fatal("expected DeferCreateMessage to run before role REST calls")
	}

	if len(updateBody) == 0 {
		t.Fatal("expected UpdateInteractionResponse request")
	}
	var updatePayload webhookUpdatePayload
	if err := json.Unmarshal(updateBody, &updatePayload); err != nil {
		t.Fatalf("unmarshal update payload: %v", err)
	}
	if len(updatePayload.Embeds) != 1 {
		t.Fatalf("expected 1 embed, got %d", len(updatePayload.Embeds))
	}
	fields := make(map[string]string, len(updatePayload.Embeds[0].Fields))
	for _, f := range updatePayload.Embeds[0].Fields {
		fields[f.Name] = f.Value
	}
	if !strings.Contains(fields["Added"], discord.RoleMention(roleAddOK)) || strings.Contains(fields["Added"], discord.RoleMention(roleAddFail)) {
		t.Fatalf("unexpected Added field: %q", fields["Added"])
	}
	if !strings.Contains(fields["Removed"], discord.RoleMention(roleRemoveOK)) || strings.Contains(fields["Removed"], discord.RoleMention(roleRemoveFail)) {
		t.Fatalf("unexpected Removed field: %q", fields["Removed"])
	}
	expectedFailed := fmt.Sprintf("%s\n%s\n", discord.RoleMention(roleAddFail), discord.RoleMention(roleRemoveFail))
	if fields["Failed"] != expectedFailed {
		t.Fatalf("expected Failed field %q preserving panel order, got %q", expectedFailed, fields["Failed"])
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

			var mu sync.Mutex
			var deletedPaths []string
			var dbRowsRemainingOnFirstDelete int64 = -1
			var updateBody []byte
			var restCalledBeforeDefer bool
			var deferSeen atomic.Bool

			client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
					body, _ := io.ReadAll(req.Body)
					mu.Lock()
					updateBody = body
					mu.Unlock()
					return jsonResponse(http.StatusOK, `{"id":"70999"}`), nil
				}
				if req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "/messages/") {
					mu.Lock()
					if !deferSeen.Load() {
						restCalledBeforeDefer = true
					}
					if dbRowsRemainingOnFirstDelete == -1 {
						gdb.Model(&models.RolePanel{}).Where("id = ?", panel.ID).Count(&dbRowsRemainingOnFirstDelete)
					}
					deletedPaths = append(deletedPaths, req.URL.Path)
					mu.Unlock()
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

			ev, capture := makeDeletePanelCommandEvent(t, client, guildID, modID, panel.ID)
			capture.onRespond = func(_ discord.InteractionResponseType, _ discord.InteractionResponseData) {
				deferSeen.Store(true)
			}
			roleCmd := Command(c)
			if err := roleCmd.CommandHandler()(ev); err != nil {
				t.Fatalf("delete command handler returned error: %v", err)
			}

			respCalls, respType, respData, _ := capture.snapshot()
			if respCalls != 1 || respType != discord.InteractionResponseTypeDeferredCreateMessage {
				t.Fatalf("expected 1 DeferredCreateMessage response, got calls=%d type=%v", respCalls, respType)
			}
			if deferData, ok := respData.(discord.MessageCreate); ok && deferData.Flags.Has(discord.MessageFlagEphemeral) {
				t.Fatalf("expected non-ephemeral deferred response for /role/panel/delete, got flags=%v", deferData.Flags)
			}
			if restCalledBeforeDefer {
				t.Fatal("expected DeferCreateMessage to run before DeleteMessage REST calls")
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

			if len(updateBody) == 0 {
				t.Fatal("expected UpdateInteractionResponse confirmation request")
			}
			var updatePayload webhookUpdatePayload
			if err := json.Unmarshal(updateBody, &updatePayload); err != nil {
				t.Fatalf("unmarshal update payload: %v", err)
			}
			if len(updatePayload.Embeds) != 1 || !strings.Contains(updatePayload.Embeds[0].Description, panel.Name) {
				t.Fatalf("expected deletion confirmation embed for %q, got %+v", panel.Name, updatePayload.Embeds)
			}
		})
	}
}

func TestRolePanelPlaceCreate_DefersBeforeCreateAndOrderedReactions(t *testing.T) {
	loadTestLocales(t)

	t.Run("defers update then creates message adds reactions in order and updates interaction response", func(t *testing.T) {
		c, gdb := setupRoleTestDB(t)

		guildID := snowflake.ID(71100)
		botID := snowflake.ID(71101)
		modID := snowflake.ID(71102)
		channelID := snowflake.ID(71103)
		createdMessageID := snowflake.ID(71104)

		roles := []models.Role{
			{ID: snowflake.ID(71201), Name: "Alpha", Emoji: &discord.ComponentEmoji{Name: "🔥"}},
			{ID: snowflake.ID(71202), Name: "Beta"},
			{ID: snowflake.ID(71203), Name: "Gamma", Emoji: &discord.ComponentEmoji{Name: "⭐"}},
			{ID: snowflake.ID(71204), Name: "Delta"},
		}
		if err := gdb.Create(&models.Guild{ID: guildID, Name: "PlaceGuild"}).Error; err != nil {
			t.Fatalf("create guild: %v", err)
		}
		panel := models.RolePanel{
			ID:      uuid.New(),
			Name:    "Reaction Panel",
			GuildID: guildID,
			Roles:   roles,
		}
		if err := gdb.Create(&panel).Error; err != nil {
			t.Fatalf("create panel: %v", err)
		}
		place := models.RolePanelPlaced{
			ID:          uuid.New(),
			GuildID:     guildID,
			ChannelID:   channelID,
			RolePanelID: panel.ID,
			Name:        panel.Name,
			Type:        RolePanelPlacedTypeReaction,
			Roles:       roles,
		}
		if err := gdb.Create(&place).Error; err != nil {
			t.Fatalf("create place: %v", err)
		}

		var mu sync.Mutex
		var timeline []string
		var updateBody []byte

		client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.Path == fmt.Sprintf("/api/v10/channels/%s/messages", channelID):
				mu.Lock()
				timeline = append(timeline, "create_message")
				mu.Unlock()
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"id":"%s","channel_id":"%s"}`, createdMessageID, channelID)), nil
			case req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/reactions/"):
				parts := strings.Split(req.URL.Path, "/reactions/")
				emojiPart := strings.TrimSuffix(parts[1], "/@me")
				decoded, _ := url.PathUnescape(emojiPart)
				mu.Lock()
				timeline = append(timeline, "add_reaction:"+decoded)
				mu.Unlock()
				return jsonResponse(http.StatusNoContent, ``), nil
			case req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/"):
				body, _ := io.ReadAll(req.Body)
				mu.Lock()
				updateBody = body
				timeline = append(timeline, "update_interaction_response")
				mu.Unlock()
				return jsonResponse(http.StatusOK, `{"id":"7200003"}`), nil
			default:
				return jsonResponse(http.StatusOK, `{}`), nil
			}
		}))

		ev, capture := makePlaceCreateComponentEvent(t, client, guildID, channelID, modID, place.ID)
		capture.onRespond = func(respType discord.InteractionResponseType, _ discord.InteractionResponseData) {
			mu.Lock()
			timeline = append(timeline, fmt.Sprintf("respond:%d", respType))
			mu.Unlock()
		}

		roleCmd := Command(c)
		if err := roleCmd.ComponentHandler()(ev); err != nil {
			t.Fatalf("place create handler returned error: %v", err)
		}

		respCalls, respType, _, _ := capture.snapshot()
		if respCalls != 1 || respType != discord.InteractionResponseTypeDeferredUpdateMessage {
			t.Fatalf("expected 1 DeferredUpdateMessage response, got calls=%d type=%v", respCalls, respType)
		}

		expectedTimeline := []string{
			fmt.Sprintf("respond:%d", discord.InteractionResponseTypeDeferredUpdateMessage),
			"create_message",
			"add_reaction:🔥",
			"add_reaction:" + discordutil.Index2Emoji(1),
			"add_reaction:⭐",
			"add_reaction:" + discordutil.Index2Emoji(3),
			"update_interaction_response",
		}
		if len(timeline) != len(expectedTimeline) {
			t.Fatalf("unexpected timeline length %d: got %v, want %v", len(timeline), timeline, expectedTimeline)
		}
		for i := range expectedTimeline {
			if timeline[i] != expectedTimeline[i] {
				t.Fatalf("timeline[%d] = %q, want %q (full=%v)", i, timeline[i], expectedTimeline[i], timeline)
			}
		}

		if len(updateBody) == 0 {
			t.Fatal("expected UpdateInteractionResponse payload")
		}
		var updatePayload webhookUpdatePayload
		if err := json.Unmarshal(updateBody, &updatePayload); err != nil {
			t.Fatalf("unmarshal update payload: %v", err)
		}
		if len(updatePayload.Embeds) != 1 || updatePayload.Embeds[0].Title == "" {
			t.Fatalf("expected panel created embed, got %+v", updatePayload.Embeds)
		}
	})

	t.Run("empty panel roles returns error without deferring", func(t *testing.T) {
		c, gdb := setupRoleTestDB(t)

		guildID := snowflake.ID(71150)
		botID := snowflake.ID(71151)
		modID := snowflake.ID(71152)
		channelID := snowflake.ID(71153)

		if err := gdb.Create(&models.Guild{ID: guildID, Name: "EmptyPlaceGuild"}).Error; err != nil {
			t.Fatalf("create guild: %v", err)
		}
		panel := models.RolePanel{
			ID:      uuid.New(),
			Name:    "Empty Panel",
			GuildID: guildID,
		}
		if err := gdb.Create(&panel).Error; err != nil {
			t.Fatalf("create panel: %v", err)
		}
		place := models.RolePanelPlaced{
			ID:          uuid.New(),
			GuildID:     guildID,
			ChannelID:   channelID,
			RolePanelID: panel.ID,
			Name:        panel.Name,
			Type:        RolePanelPlacedTypeReaction,
		}
		if err := gdb.Create(&place).Error; err != nil {
			t.Fatalf("create place: %v", err)
		}

		var restCalls atomic.Int32
		client := newParallelRoleTestClient(botID, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			restCalls.Add(1)
			return jsonResponse(http.StatusOK, `{}`), nil
		}))

		ev, capture := makePlaceCreateComponentEvent(t, client, guildID, channelID, modID, place.ID)
		roleCmd := Command(c)
		if err := roleCmd.ComponentHandler()(ev); err != nil {
			t.Fatalf("expected generic error wrapper to return nil, got %v", err)
		}

		respCalls, respType, _, _ := capture.snapshot()
		if respCalls != 1 || respType != discord.InteractionResponseTypeCreateMessage {
			t.Fatalf("expected immediate error CreateMessage without deferring, got calls=%d type=%v", respCalls, respType)
		}
		if restCalls.Load() != 0 {
			t.Fatalf("expected 0 REST calls for empty panel, got %d", restCalls.Load())
		}
	})
}

func TestRolePanelSelectMenu_DefersFastAndParallelizesBounded(t *testing.T) {
	loadTestLocales(t)
	c, gdb := setupRoleTestDB(t)

	guildID := snowflake.ID(72100)
	botID := snowflake.ID(72101)
	userID := snowflake.ID(72102)
	const roleCount = 10
	const restLatency = 40 * time.Millisecond

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "PerfSelectGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	panel := models.RolePanel{ID: uuid.New(), Name: "Perf Panel", GuildID: guildID}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}

	roles := make([]models.Role, roleCount)
	var memberRoles, selectedRoles []snowflake.ID
	var expectedAddOrder, expectedRemoveOrder []snowflake.ID
	for i := range roleCount {
		rID := snowflake.ID(72200 + i)
		roles[i] = models.Role{ID: rID, Name: fmt.Sprintf("Role%d", i)}
		if i%2 == 0 {
			selectedRoles = append(selectedRoles, rID)
			expectedAddOrder = append(expectedAddOrder, rID)
		} else {
			memberRoles = append(memberRoles, rID)
			expectedRemoveOrder = append(expectedRemoveOrder, rID)
		}
	}
	place := models.RolePanelPlaced{
		ID:          uuid.New(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(7000002),
		RolePanelID: panel.ID,
		Name:        panel.Name,
		Type:        RolePanelPlacedTypeSelectMenu,
		Roles:       roles,
	}
	if err := gdb.Create(&place).Error; err != nil {
		t.Fatalf("create place: %v", err)
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var mu sync.Mutex
	var updateBody []byte

	client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			updateBody = body
			mu.Unlock()
			return jsonResponse(http.StatusOK, `{"id":"72199"}`), nil
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(restLatency)
		inFlight.Add(-1)
		return jsonResponse(http.StatusNoContent, ``), nil
	}))
	for _, r := range roles {
		client.Caches.AddRole(discord.Role{ID: r.ID, GuildID: guildID, Name: r.Name})
	}

	ev, capture := makeSelectMenuUseEvent(t, client, guildID, place.ID, userID, memberRoles, selectedRoles)
	roleCmd := Command(c)

	start := time.Now()
	if err := roleCmd.ComponentHandler()(ev); err != nil {
		t.Fatalf("select_menu handler returned error: %v", err)
	}
	totalElapsed := time.Since(start)

	_, respType, _, ackedAt := capture.snapshot()
	if respType != discord.InteractionResponseTypeDeferredCreateMessage {
		t.Fatalf("expected DeferredCreateMessage, got %v", respType)
	}
	ackElapsed := ackedAt.Sub(start)
	if ackElapsed >= 100*time.Millisecond {
		t.Fatalf("expected time-to-ACK < 100ms, got %v", ackElapsed)
	}
	if peak := maxInFlight.Load(); peak < 2 || peak > rolePanelRestConcurrency {
		t.Fatalf("expected bounded concurrency in [2, %d], got peak=%d", rolePanelRestConcurrency, peak)
	}
	// Sequential would take >= 10 * 40ms = 400ms; limit-4 parallel takes ~3 batches (~120ms).
	if totalElapsed >= 300*time.Millisecond {
		t.Fatalf("expected parallel wall-clock speedup (< 300ms for 10x40ms calls), got %v", totalElapsed)
	}

	var updatePayload webhookUpdatePayload
	if err := json.Unmarshal(updateBody, &updatePayload); err != nil {
		t.Fatalf("unmarshal update payload: %v", err)
	}
	fields := make(map[string]string, len(updatePayload.Embeds[0].Fields))
	for _, f := range updatePayload.Embeds[0].Fields {
		fields[f.Name] = f.Value
	}
	var wantAdd, wantRemove strings.Builder
	for _, id := range expectedAddOrder {
		fmt.Fprintf(&wantAdd, "%s\n", discord.RoleMention(id))
	}
	for _, id := range expectedRemoveOrder {
		fmt.Fprintf(&wantRemove, "%s\n", discord.RoleMention(id))
	}
	if fields["Added"] != wantAdd.String() {
		t.Fatalf("Added field order mismatch:\ngot:  %q\nwant: %q", fields["Added"], wantAdd.String())
	}
	if fields["Removed"] != wantRemove.String() {
		t.Fatalf("Removed field order mismatch:\ngot:  %q\nwant: %q", fields["Removed"], wantRemove.String())
	}
}

func TestRolePanelDelete_DefersFastAndParallelizesBounded(t *testing.T) {
	loadTestLocales(t)
	c, gdb := setupRoleTestDB(t)

	guildID := snowflake.ID(72300)
	botID := snowflake.ID(72301)
	modID := snowflake.ID(72302)
	const panelCount = 8
	const restLatency = 40 * time.Millisecond

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "PerfDeleteGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	panel := models.RolePanel{ID: uuid.New(), Name: "Perf Delete Panel", GuildID: guildID}
	if err := gdb.Create(&panel).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	for i := range panelCount {
		msgID := snowflake.ID(72400 + i)
		p := models.RolePanelPlaced{
			ID:          uuid.New(),
			GuildID:     guildID,
			RolePanelID: panel.ID,
			ChannelID:   snowflake.ID(72500 + i),
			MessageID:   &msgID,
			Name:        panel.Name,
		}
		if err := gdb.Create(&p).Error; err != nil {
			t.Fatalf("create placement: %v", err)
		}
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var deletedCount atomic.Int32

	client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
			return jsonResponse(http.StatusOK, `{"id":"72399"}`), nil
		}
		if req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "/messages/") {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(restLatency)
			inFlight.Add(-1)
			deletedCount.Add(1)
			return jsonResponse(http.StatusNoContent, ``), nil
		}
		return jsonResponse(http.StatusOK, `{}`), nil
	}))

	ev, capture := makeDeletePanelCommandEvent(t, client, guildID, modID, panel.ID)
	roleCmd := Command(c)

	start := time.Now()
	if err := roleCmd.CommandHandler()(ev); err != nil {
		t.Fatalf("delete command handler returned error: %v", err)
	}
	totalElapsed := time.Since(start)

	_, respType, _, ackedAt := capture.snapshot()
	if respType != discord.InteractionResponseTypeDeferredCreateMessage {
		t.Fatalf("expected DeferredCreateMessage, got %v", respType)
	}
	ackElapsed := ackedAt.Sub(start)
	if ackElapsed >= 100*time.Millisecond {
		t.Fatalf("expected time-to-ACK < 100ms, got %v", ackElapsed)
	}
	if deletedCount.Load() != panelCount {
		t.Fatalf("expected %d deleted messages, got %d", panelCount, deletedCount.Load())
	}
	if peak := maxInFlight.Load(); peak < 2 || peak > rolePanelRestConcurrency {
		t.Fatalf("expected bounded concurrency in [2, %d], got peak=%d", rolePanelRestConcurrency, peak)
	}
	// Sequential would take >= 8 * 40ms = 320ms; limit-4 parallel takes ~2 batches (~80ms).
	if totalElapsed >= 250*time.Millisecond {
		t.Fatalf("expected parallel wall-clock speedup (< 250ms for 8x40ms calls), got %v", totalElapsed)
	}
}

func BenchmarkRolePanelSelectMenu_10Roles(b *testing.B) {
	loadTestLocales(b)
	c, gdb := setupRoleTestDB(b)

	guildID := snowflake.ID(73100)
	botID := snowflake.ID(73101)
	userID := snowflake.ID(73102)
	const restLatency = 5 * time.Millisecond

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "BenchSelectGuild"}).Error; err != nil {
		b.Fatalf("create guild: %v", err)
	}
	panel := models.RolePanel{ID: uuid.New(), Name: "Bench Panel", GuildID: guildID}
	if err := gdb.Create(&panel).Error; err != nil {
		b.Fatalf("create panel: %v", err)
	}

	roles := make([]models.Role, 10)
	var memberRoles, selectedRoles []snowflake.ID
	for i := range 10 {
		rID := snowflake.ID(73200 + i)
		roles[i] = models.Role{ID: rID, Name: fmt.Sprintf("Role%d", i)}
		if i%2 == 0 {
			selectedRoles = append(selectedRoles, rID)
		} else {
			memberRoles = append(memberRoles, rID)
		}
	}
	place := models.RolePanelPlaced{
		ID:          uuid.New(),
		GuildID:     guildID,
		ChannelID:   snowflake.ID(7000002),
		RolePanelID: panel.ID,
		Name:        panel.Name,
		Type:        RolePanelPlacedTypeSelectMenu,
		Roles:       roles,
	}
	if err := gdb.Create(&place).Error; err != nil {
		b.Fatalf("create place: %v", err)
	}

	client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
			return jsonResponse(http.StatusOK, `{"id":"73199"}`), nil
		}
		time.Sleep(restLatency)
		return jsonResponse(http.StatusNoContent, ``), nil
	}))
	for _, r := range roles {
		client.Caches.AddRole(discord.Role{ID: r.ID, GuildID: guildID, Name: r.Name})
	}
	roleCmd := Command(c)
	handler := roleCmd.ComponentHandler()

	b.ResetTimer()
	for b.Loop() {
		ev, _ := makeSelectMenuUseEvent(b, client, guildID, place.ID, userID, memberRoles, selectedRoles)
		if err := handler(ev); err != nil {
			b.Fatalf("select_menu handler error: %v", err)
		}
	}
}

func BenchmarkRolePanelDelete_8Panels(b *testing.B) {
	loadTestLocales(b)
	c, gdb := setupRoleTestDB(b)

	guildID := snowflake.ID(73300)
	botID := snowflake.ID(73301)
	modID := snowflake.ID(73302)
	const restLatency = 5 * time.Millisecond

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "BenchDeleteGuild"}).Error; err != nil {
		b.Fatalf("create guild: %v", err)
	}

	client := newParallelRoleTestClient(botID, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/webhooks/") {
			return jsonResponse(http.StatusOK, `{"id":"73399"}`), nil
		}
		if req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "/messages/") {
			time.Sleep(restLatency)
			return jsonResponse(http.StatusNoContent, ``), nil
		}
		return jsonResponse(http.StatusOK, `{}`), nil
	}))
	roleCmd := Command(c)
	handler := roleCmd.CommandHandler()

	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		panel := models.RolePanel{ID: uuid.New(), Name: "Bench Delete Panel", GuildID: guildID}
		if err := gdb.Create(&panel).Error; err != nil {
			b.Fatalf("create panel: %v", err)
		}
		for i := range 8 {
			msgID := snowflake.ID(73400 + i)
			p := models.RolePanelPlaced{
				ID:          uuid.New(),
				GuildID:     guildID,
				RolePanelID: panel.ID,
				ChannelID:   snowflake.ID(73500 + i),
				MessageID:   &msgID,
				Name:        panel.Name,
			}
			if err := gdb.Create(&p).Error; err != nil {
				b.Fatalf("create placement: %v", err)
			}
		}
		ev, _ := makeDeletePanelCommandEvent(b, client, guildID, modID, panel.ID)
		b.StartTimer()
		if err := handler(ev); err != nil {
			b.Fatalf("delete command handler error: %v", err)
		}
	}
}
