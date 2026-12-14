package discordutil

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

func assertEmptyAllowedMentions(t *testing.T, am *discord.AllowedMentions) {
	t.Helper()
	if am == nil {
		t.Fatal("expected AllowedMentions to be non-nil, got nil")
	}
	if len(am.Parse) != 0 {
		t.Errorf("expected empty AllowedMentions.Parse, got %v", am.Parse)
	}
	if len(am.Users) != 0 {
		t.Errorf("expected empty AllowedMentions.Users, got %v", am.Users)
	}
	if len(am.Roles) != 0 {
		t.Errorf("expected empty AllowedMentions.Roles, got %v", am.Roles)
	}
	if am.RepliedUser {
		t.Errorf("expected AllowedMentions.RepliedUser to be false, got true")
	}
}

func assertJSONOmitsEveryoneParse(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("failed to marshal payload: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("failed to unmarshal payload: %v", err)
	}
	amRaw, exists := payload["allowed_mentions"]
	if !exists || amRaw == nil {
		t.Fatalf("expected non-nil allowed_mentions in JSON payload: %s", string(raw))
	}
	amMap, ok := amRaw.(map[string]any)
	if !ok {
		t.Fatalf("expected allowed_mentions object, got %T: %s", amRaw, string(raw))
	}
	if parseRaw, ok := amMap["parse"]; ok && parseRaw != nil {
		parseList, ok := parseRaw.([]any)
		if !ok {
			t.Fatalf("expected parse array, got %T", parseRaw)
		}
		for _, item := range parseList {
			if s, ok := item.(string); ok && s == "everyone" {
				t.Fatalf("expected allowed_mentions.parse not to include everyone: %s", string(raw))
			}
		}
	}
}

func TestNewMessageBuilder_DefaultAllowedMentions(t *testing.T) {
	msgCreate := NewMessageBuilder().
		SetContent("Notice @everyone").
		BuildCreate()
	assertEmptyAllowedMentions(t, msgCreate.AllowedMentions)
	assertJSONOmitsEveryoneParse(t, msgCreate)

	webhookCreate := NewMessageBuilder().
		SetContent("Notice @everyone").
		BuildWebhookCreate("pin", "", "")
	assertEmptyAllowedMentions(t, webhookCreate.AllowedMentions)
	assertJSONOmitsEveryoneParse(t, webhookCreate)

	msgUpdate := NewMessageBuilder().
		SetContent("Notice @everyone").
		BuildUpdate()
	assertEmptyAllowedMentions(t, msgUpdate.AllowedMentions)
	assertJSONOmitsEveryoneParse(t, msgUpdate)

	webhookUpdate := NewMessageBuilder().
		SetContent("Notice @everyone").
		BuildWebhookUpdate()
	assertEmptyAllowedMentions(t, webhookUpdate.AllowedMentions)
	assertJSONOmitsEveryoneParse(t, webhookUpdate)
}

func TestNewMessageBuilderFromMessage_DefaultAllowedMentions(t *testing.T) {
	orig := discord.Message{
		Content: "Notice @everyone",
	}

	b := NewMessageBuilderFromMessage(orig)
	assertEmptyAllowedMentions(t, b.BuildCreate().AllowedMentions)
	assertEmptyAllowedMentions(t, b.BuildUpdate().AllowedMentions)
	assertEmptyAllowedMentions(t, b.BuildWebhookCreate("pin", "", "").AllowedMentions)
	assertEmptyAllowedMentions(t, b.BuildWebhookUpdate().AllowedMentions)
}

func TestMessageBuilder_ClearAllowedMentions(t *testing.T) {
	userID := snowflake.ID(123456789)
	roleID := snowflake.ID(987654321)

	b := NewMessageBuilder().
		SetContent("Hello <@123456789>").
		SetAllowedMentions(&discord.AllowedMentions{
			Parse:       []discord.AllowedMentionType{discord.AllowedMentionTypeUsers},
			Users:       []snowflake.ID{userID},
			Roles:       []snowflake.ID{roleID},
			RepliedUser: true,
		})

	got := b.BuildCreate().AllowedMentions
	if got == nil || !slices.Contains(got.Users, userID) || !slices.Contains(got.Roles, roleID) || !got.RepliedUser {
		t.Fatalf("expected explicit AllowedMentions to be preserved, got %+v", got)
	}

	b.ClearAllowedMentions()
	assertEmptyAllowedMentions(t, b.BuildCreate().AllowedMentions)
	assertEmptyAllowedMentions(t, b.BuildWebhookCreate("pin", "", "").AllowedMentions)
}
