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
	"strings"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/database/models"
)

func makePanelAutocompleteEvent(
	tb testing.TB,
	client *bot.Client,
	guildID snowflake.ID,
	query string,
) (*events.AutocompleteInteractionCreate, *[]discord.AutocompleteChoice) {
	tb.Helper()

	payload, err := json.Marshal(map[string]any{
		"type":           int(discord.InteractionTypeAutocomplete),
		"id":             "7500001",
		"application_id": client.ApplicationID.String(),
		"token":          "panel-ac-token",
		"version":        1,
		"locale":         "en-US",
		"guild_id":       guildID.String(),
		"channel":        map[string]any{"id": "7500002", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": "7500003", "username": "mod"},
			"permissions": "8",
		},
		"data": map[string]any{
			"id":   "7500004",
			"type": int(discord.ApplicationCommandTypeSlash),
			"name": "role",
			"options": []map[string]any{
				{
					"name": "panel",
					"type": int(discord.ApplicationCommandOptionTypeSubCommandGroup),
					"options": []map[string]any{
						{
							"name": "place",
							"type": int(discord.ApplicationCommandOptionTypeSubCommand),
							"options": []map[string]any{
								{
									"name":    "panel",
									"type":    int(discord.ApplicationCommandOptionTypeString),
									"value":   query,
									"focused": true,
								},
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		tb.Fatalf("marshal autocomplete interaction: %v", err)
	}

	var aci discord.AutocompleteInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		tb.Fatalf("unmarshal autocomplete interaction: %v", err)
	}

	var gotChoices []discord.AutocompleteChoice
	ev := &events.AutocompleteInteractionCreate{
		GenericEvent:            events.NewGenericEvent(client, 0, 0),
		AutocompleteInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, d discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			if res, ok := d.(discord.AutocompleteResult); ok {
				gotChoices = res.Choices
			}
			return nil
		},
	}
	return ev, &gotChoices
}

func deterministicPanelUUID(n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", n))
}

func TestPanelAutocomplete_CapsAt25AndOrdersByIDAsc(t *testing.T) {
	c, gdb, _ := setupRoleSQLCounterDB(t, true)
	guildID := snowflake.ID(91001)
	otherGuildID := snowflake.ID(91002)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "PrimaryGuild"}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}
	if err := gdb.Create(&models.Guild{ID: otherGuildID, Name: "OtherGuild"}).Error; err != nil {
		t.Fatalf("seed other guild: %v", err)
	}

	// Insert 40 panels in reverse ID order so ORDER BY id ASC is genuinely exercised.
	for i := 40; i >= 1; i-- {
		panel := models.RolePanel{
			ID:          deterministicPanelUUID(i),
			Name:        fmt.Sprintf("Role Panel %02d", i),
			Description: strings.Repeat("description-", 20),
			GuildID:     guildID,
		}
		if err := gdb.Create(&panel).Error; err != nil {
			t.Fatalf("seed panel %d: %v", i, err)
		}
	}
	// Seed a panel in another guild that should never appear.
	if err := gdb.Create(&models.RolePanel{
		ID:      deterministicPanelUUID(0),
		Name:    "Role Panel 00",
		GuildID: otherGuildID,
	}).Error; err != nil {
		t.Fatalf("seed other guild panel: %v", err)
	}

	client := newRoleTestClient(snowflake.ID(91000), nil)

	for _, query := range []string{"", "Role Panel"} {
		t.Run(fmt.Sprintf("query=%q", query), func(t *testing.T) {
			ev, gotChoices := makePanelAutocompleteEvent(t, client, guildID, query)
			if err := panelAutocomplete(c, ev); err != nil {
				t.Fatalf("panelAutocomplete returned error: %v", err)
			}

			if len(*gotChoices) != 25 {
				t.Fatalf("expected 25 choices, got %d", len(*gotChoices))
			}

			for i, ch := range *gotChoices {
				sc, ok := ch.(discord.AutocompleteChoiceString)
				if !ok {
					t.Fatalf("choice %d: expected AutocompleteChoiceString, got %T", i, ch)
				}
				wantID := deterministicPanelUUID(i + 1)
				wantName := fmt.Sprintf("Role Panel %02d", i+1)
				if sc.Value != wantID.String() {
					t.Errorf("choice %d: value = %q, want %q", i, sc.Value, wantID.String())
				}
				if sc.Name != wantName {
					t.Errorf("choice %d: name = %q, want %q", i, sc.Name, wantName)
				}
			}
		})
	}
}

func TestPanelAutocomplete_DuplicateNameDisambiguation(t *testing.T) {
	c, gdb, _ := setupRoleSQLCounterDB(t, false)
	guildID := snowflake.ID(92001)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "DupGuild"}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}

	// Panels 1 and 2 share "Colors" (both inside top 25 -> disambiguated with ID).
	// Panel 3 has unique name "Games" (no ID suffix).
	// Panel 4 shares "Split" with panel 30 (panel 30 is outside top 25 -> panel 4 omits ID suffix).
	panels := []models.RolePanel{
		{ID: deterministicPanelUUID(1), Name: "Colors", GuildID: guildID},
		{ID: deterministicPanelUUID(2), Name: "Colors", GuildID: guildID},
		{ID: deterministicPanelUUID(3), Name: "Games", GuildID: guildID},
		{ID: deterministicPanelUUID(4), Name: "Split", GuildID: guildID},
	}
	for i := 5; i <= 29; i++ {
		panels = append(panels, models.RolePanel{
			ID:      deterministicPanelUUID(i),
			Name:    fmt.Sprintf("Filler %02d", i),
			GuildID: guildID,
		})
	}
	panels = append(panels, models.RolePanel{
		ID:      deterministicPanelUUID(30),
		Name:    "Split",
		GuildID: guildID,
	})
	for _, p := range panels {
		if err := gdb.Create(&p).Error; err != nil {
			t.Fatalf("seed panel %s: %v", p.ID, err)
		}
	}

	client := newRoleTestClient(snowflake.ID(92000), nil)
	ev, gotChoices := makePanelAutocompleteEvent(t, client, guildID, "")
	if err := panelAutocomplete(c, ev); err != nil {
		t.Fatalf("panelAutocomplete returned error: %v", err)
	}

	if len(*gotChoices) != 25 {
		t.Fatalf("expected 25 choices, got %d", len(*gotChoices))
	}

	wantFirstFour := []discord.AutocompleteChoiceString{
		{Name: fmt.Sprintf("Colors (%s)", deterministicPanelUUID(1)), Value: deterministicPanelUUID(1).String()},
		{Name: fmt.Sprintf("Colors (%s)", deterministicPanelUUID(2)), Value: deterministicPanelUUID(2).String()},
		{Name: "Games", Value: deterministicPanelUUID(3).String()},
		{Name: "Split", Value: deterministicPanelUUID(4).String()},
	}
	for i, want := range wantFirstFour {
		got, ok := (*gotChoices)[i].(discord.AutocompleteChoiceString)
		if !ok {
			t.Fatalf("choice %d: expected AutocompleteChoiceString, got %T", i, (*gotChoices)[i])
		}
		if got.Name != want.Name || got.Value != want.Value {
			t.Errorf("choice %d = %+v, want %+v", i, got, want)
		}
	}

	// Filtering specifically for "Split" brings both into the top 25, so both get disambiguated.
	evSplit, splitChoices := makePanelAutocompleteEvent(t, client, guildID, "Split")
	if err := panelAutocomplete(c, evSplit); err != nil {
		t.Fatalf("panelAutocomplete(Split) returned error: %v", err)
	}
	if len(*splitChoices) != 2 {
		t.Fatalf("expected 2 Split choices, got %d", len(*splitChoices))
	}
	wantSplit := []discord.AutocompleteChoiceString{
		{Name: fmt.Sprintf("Split (%s)", deterministicPanelUUID(4)), Value: deterministicPanelUUID(4).String()},
		{Name: fmt.Sprintf("Split (%s)", deterministicPanelUUID(30)), Value: deterministicPanelUUID(30).String()},
	}
	for i, want := range wantSplit {
		got, ok := (*splitChoices)[i].(discord.AutocompleteChoiceString)
		if !ok {
			t.Fatalf("split choice %d: expected AutocompleteChoiceString, got %T", i, (*splitChoices)[i])
		}
		if got.Name != want.Name || got.Value != want.Value {
			t.Errorf("split choice %d = %+v, want %+v", i, got, want)
		}
	}
}

func TestPanelAutocomplete_ProjectsColumnsAndAppliesOrderLimitAndEscapedLike(t *testing.T) {
	c, gdb, counter := setupRoleSQLCounterDB(t, true)
	guildID := snowflake.ID(93001)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "SQLGuild"}).Error; err != nil {
		t.Fatalf("seed guild: %v", err)
	}
	if err := gdb.Create(&models.RolePanel{
		ID:          deterministicPanelUUID(1),
		Name:        "Alpha_Panel",
		Description: "Large description that should not be selected",
		Roles: []models.Role{
			{ID: snowflake.ID(93101), Name: "Admin"},
		},
		GuildID: guildID,
	}).Error; err != nil {
		t.Fatalf("seed panel: %v", err)
	}

	client := newRoleTestClient(snowflake.ID(93000), nil)
	ev, _ := makePanelAutocompleteEvent(t, client, guildID, `50%_test\`)

	counter.Reset()
	if err := panelAutocomplete(c, ev); err != nil {
		t.Fatalf("panelAutocomplete returned error: %v", err)
	}

	var panelQuery string
	for _, q := range counter.Snapshot() {
		if strings.Contains(q, "role_panels") {
			panelQuery = q
			break
		}
	}
	if panelQuery == "" {
		t.Fatalf("expected a query against role_panels, got: %v", counter.Snapshot())
	}

	if !strings.Contains(panelQuery, "SELECT `id`,`name` FROM `role_panels`") {
		t.Errorf("expected projected SELECT `id`,`name`, got SQL: %s", panelQuery)
	}
	for _, forbidden := range []string{"description", "roles", "updated_at", "applied_at", "SELECT *"} {
		if strings.Contains(strings.ToLower(panelQuery), strings.ToLower(forbidden)) {
			t.Errorf("unexpected column/wildcard %q in SQL: %s", forbidden, panelQuery)
		}
	}
	if !strings.Contains(panelQuery, "ORDER BY id ASC") {
		t.Errorf("expected ORDER BY id ASC in SQL: %s", panelQuery)
	}
	if !strings.Contains(panelQuery, "LIMIT 25") {
		t.Errorf("expected LIMIT 25 in SQL: %s", panelQuery)
	}
	if !strings.Contains(panelQuery, `%50\%\_test\\%`) {
		t.Errorf("expected escaped LIKE pattern in SQL: %s", panelQuery)
	}
}

func TestEscapeLike(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "plain", want: "plain"},
		{in: "100%", want: `100\%`},
		{in: "role_panel", want: `role\_panel`},
		{in: `a\b`, want: `a\\b`},
		{in: `\%_`, want: `\\\%\_`},
	}

	for _, tc := range tests {
		if got := escapeLike(tc.in); got != tc.want {
			t.Errorf("escapeLike(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func BenchmarkPanelAutocomplete(b *testing.B) {
	c, gdb, _ := setupRoleSQLCounterDB(b, false)
	guildID := snowflake.ID(94001)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "BenchGuild"}).Error; err != nil {
		b.Fatalf("seed guild: %v", err)
	}

	rolesPayload := make([]models.Role, 15)
	for j := range rolesPayload {
		rolesPayload[j] = models.Role{
			ID:   snowflake.ID(94100 + j),
			Name: fmt.Sprintf("Bench Role %02d", j),
			Emoji: &discord.ComponentEmoji{
				Name: "🎯",
			},
		}
	}
	descPayload := strings.Repeat("Role panel detailed description for autocomplete benchmark. ", 25)

	const numPanels = 250
	for i := 1; i <= numPanels; i++ {
		name := fmt.Sprintf("Panel %03d", i)
		if i%10 == 0 {
			name = "Shared Panel"
		}
		panel := models.RolePanel{
			ID:          deterministicPanelUUID(i),
			Name:        name,
			Description: descPayload,
			Roles:       rolesPayload,
			GuildID:     guildID,
		}
		if err := gdb.Create(&panel).Error; err != nil {
			b.Fatalf("seed panel %d: %v", i, err)
		}
	}

	client := newRoleTestClient(snowflake.ID(94000), nil)
	ev, gotChoices := makePanelAutocompleteEvent(b, client, guildID, "Panel")

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := panelAutocomplete(c, ev); err != nil {
			b.Fatalf("panelAutocomplete failed: %v", err)
		}
		if len(*gotChoices) == 0 {
			b.Fatal("expected non-empty choices")
		}
	}
}
