package setting

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/permissions"
)

func setupConcurrentSettingDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	dsn := filepath.Join(t.TempDir(), "setting_concurrent.db") + "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}, &models.BumpSchedule{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("create table %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func newTestNoticeModalEvent(
	t *testing.T,
	guildID snowflake.ID,
	customID string,
	msgTitle, msgBody, remindTitle, remindBody string,
) *events.ModalSubmitInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id":             "9100001",
		"application_id": "9100000",
		"type":           int(discord.InteractionTypeModalSubmit),
		"token":          "setting-modal-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel": map[string]any{
			"id":   "9100002",
			"type": 0,
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       "9100003",
				"username": "admin",
			},
			"roles":       []string{},
			"permissions": "8",
		},
		"data": map[string]any{
			"custom_id": customID,
			"components": []map[string]any{
				{
					"type": int(discord.ComponentTypeActionRow),
					"components": []map[string]any{
						{"type": int(discord.ComponentTypeTextInput), "custom_id": "message_title", "value": msgTitle},
					},
				},
				{
					"type": int(discord.ComponentTypeActionRow),
					"components": []map[string]any{
						{"type": int(discord.ComponentTypeTextInput), "custom_id": "message", "value": msgBody},
					},
				},
				{
					"type": int(discord.ComponentTypeActionRow),
					"components": []map[string]any{
						{"type": int(discord.ComponentTypeTextInput), "custom_id": "remind.message_title", "value": remindTitle},
					},
				},
				{
					"type": int(discord.ComponentTypeActionRow),
					"components": []map[string]any{
						{"type": int(discord.ComponentTypeTextInput), "custom_id": "remind.message", "value": remindBody},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal modal payload: %v", err)
	}
	var msi discord.ModalSubmitInteraction
	if err := json.Unmarshal(payload, &msi); err != nil {
		t.Fatalf("unmarshal modal interaction: %v", err)
	}
	client := &bot.Client{ApplicationID: snowflake.ID(9100000)}
	return &events.ModalSubmitInteractionCreate{
		GenericEvent:           events.NewGenericEvent(client, 0, 0),
		ModalSubmitInteraction: msi,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func TestSettingUIHandlers_TargetedUpdates_BooleansAndNulls(t *testing.T) {
	c, gdb := setupConcurrentSettingDB(t)
	guildID := snowflake.ID(50001)
	role1 := snowflake.ID(51001)
	role2 := snowflake.ID(51002)
	permRole := snowflake.ID(51003)

	var p permissions.Permission
	p.Set("level.rank", true)

	if err := gdb.Create(&models.Guild{
		ID:               guildID,
		Name:             "SettingsGuild",
		LocaleOverride:   discord.LocaleEnglishUS,
		Permissions:      map[snowflake.ID]permissions.Permission{permRole: p},
		RemindCount:      17,
		LevelingDisabled: false,
		BumpEnabled:      true,
		UpEnabled:        true,
		BumpMention:      &role1,
		UpMention:        &role2,
	}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	var mu sync.Mutex
	var updateSQLs []string
	if err := gdb.Callback().Update().After("gorm:update").Register("test_capture_setting_updates", func(tx *gorm.DB) {
		mu.Lock()
		updateSQLs = append(updateSQLs, tx.Statement.SQL.String())
		mu.Unlock()
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() { _ = gdb.Callback().Update().Remove("test_capture_setting_updates") }()

	client := &bot.Client{ApplicationID: snowflake.ID(9100000)}

	makeBtn := func(customID string) *events.ComponentInteractionCreate {
		ev, _, _ := newTestComponentEvent(t, client, guildID, customID, map[string]any{
			"component_type": int(discord.ComponentTypeButton),
		})
		return ev
	}
	makeRoleSelect := func(customID string, vals []string) *events.ComponentInteractionCreate {
		ev, _, _ := newTestComponentEvent(t, client, guildID, customID, map[string]any{
			"component_type": int(discord.ComponentTypeRoleSelectMenu),
			"values":         vals,
		})
		return ev
	}

	// Disable leveling -> leveling_disabled = true, then re-enable -> leveling_disabled = false.
	if err := handleLevelingSet(false)(c, makeBtn(customIDLevelingDisable)); err != nil {
		t.Fatalf("handleLevelingSet(false): %v", err)
	}
	if err := handleLevelingSet(true)(c, makeBtn(customIDLevelingEnable)); err != nil {
		t.Fatalf("handleLevelingSet(true): %v", err)
	}
	// Set bump_enabled = false and up_enabled = false.
	if err := handleBumpSet(false)(c, makeBtn(customIDBumpDisable)); err != nil {
		t.Fatalf("handleBumpSet(false): %v", err)
	}
	if err := handleUpSet(false)(c, makeBtn(customIDUpDisable)); err != nil {
		t.Fatalf("handleUpSet(false): %v", err)
	}
	// Select then clear bump_mention and up_mention.
	if err := handleBumpMentionSelect(c, makeRoleSelect(customIDBumpMentionSelect, []string{role2.String()})); err != nil {
		t.Fatalf("handleBumpMentionSelect: %v", err)
	}
	if err := handleBumpMentionClear(c, makeBtn(customIDBumpMentionClear)); err != nil {
		t.Fatalf("handleBumpMentionClear: %v", err)
	}
	if err := handleUpMentionSelect(c, makeRoleSelect(customIDUpMentionSelect, []string{role1.String()})); err != nil {
		t.Fatalf("handleUpMentionSelect: %v", err)
	}
	if err := handleUpMentionClear(c, makeBtn(customIDUpMentionClear)); err != nil {
		t.Fatalf("handleUpMentionClear: %v", err)
	}
	// Modal updates for bump and up notice messages.
	if err := handleNoticeMessageModalSubmit(false)(c, newTestNoticeModalEvent(t, guildID, customIDBumpMessageModal, "BT", "BM", "BRT", "BRM")); err != nil {
		t.Fatalf("handleNoticeMessageModalSubmit(bump): %v", err)
	}
	if err := handleNoticeMessageModalSubmit(true)(c, newTestNoticeModalEvent(t, guildID, customIDUpMessageModal, "UT", "UM", "URT", "URM")); err != nil {
		t.Fatalf("handleNoticeMessageModalSubmit(up): %v", err)
	}

	// Verify no UPDATE touched unrelated columns.
	for _, sqlStr := range updateSQLs {
		for _, forbidden := range []string{"permissions", "locale_override", "remind_count"} {
			if strings.Contains(sqlStr, forbidden) {
				t.Fatalf("expected targeted UPDATE not to touch %q, got SQL: %s", forbidden, sqlStr)
			}
		}
	}

	var got models.Guild
	if err := gdb.First(&got, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if got.LevelingDisabled {
		t.Fatalf("expected LevelingDisabled=false to persist")
	}
	if got.BumpEnabled {
		t.Fatalf("expected BumpEnabled=false to persist")
	}
	if got.UpEnabled {
		t.Fatalf("expected UpEnabled=false to persist")
	}
	if got.BumpMention != nil {
		t.Fatalf("expected BumpMention=nil to persist, got %v", *got.BumpMention)
	}
	if got.UpMention != nil {
		t.Fatalf("expected UpMention=nil to persist, got %v", *got.UpMention)
	}
	if got.BumpMessageTitle != "BT" || got.BumpMessage != "BM" || got.BumpRemindMessageTitle != "BRT" || got.BumpRemindMessage != "BRM" {
		t.Fatalf("unexpected bump message fields: %+v", got)
	}
	if got.UpMessageTitle != "UT" || got.UpMessage != "UM" || got.UpRemindMessageTitle != "URT" || got.UpRemindMessage != "URM" {
		t.Fatalf("unexpected up message fields: %+v", got)
	}
	if got.LocaleOverride != discord.LocaleEnglishUS || got.RemindCount != 17 || !got.Permissions[permRole].Enabled("level.rank") {
		t.Fatalf("unrelated guild fields were clobbered: locale=%q remind_count=%d perms=%+v", got.LocaleOverride, got.RemindCount, got.Permissions)
	}
}

func TestSettingUIHandlers_ConcurrentWithLocaleOverrideAndPermissions(t *testing.T) {
	c, gdb := setupConcurrentSettingDB(t)
	guildID := snowflake.ID(50002)
	permRole := snowflake.ID(52001)

	if err := gdb.Create(&models.Guild{
		ID:               guildID,
		Name:             "ConcurrentSettingsGuild",
		LevelingDisabled: false,
		BumpEnabled:      true,
		UpEnabled:        true,
	}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	client := &bot.Client{ApplicationID: snowflake.ID(9100000)}

	var wg sync.WaitGroup
	errCh := make(chan error, 6)

	wg.Add(5)
	go func() {
		defer wg.Done()
		if err := c.SetGuildLocaleOverride(context.Background(), guildID, discord.LocaleJapanese); err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		err := gdb.Transaction(func(tx *gorm.DB) error {
			var g models.Guild
			if err := database.LockForUpdate(tx).Where("id = ?", guildID).First(&g).Error; err != nil {
				return err
			}
			var p permissions.Permission
			p.Set("message.pin", true)
			return tx.Model(&models.Guild{}).Where("id = ?", guildID).Select("permissions").Updates(&models.Guild{
				Permissions: map[snowflake.ID]permissions.Permission{permRole: p},
			}).Error
		})
		if err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		ev, _, _ := newTestComponentEvent(t, client, guildID, customIDLevelingDisable, map[string]any{
			"component_type": int(discord.ComponentTypeButton),
		})
		if err := handleLevelingSet(false)(c, ev); err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		ev, _, _ := newTestComponentEvent(t, client, guildID, customIDBumpDisable, map[string]any{
			"component_type": int(discord.ComponentTypeButton),
		})
		if err := handleBumpSet(false)(c, ev); err != nil {
			errCh <- err
		}
	}()
	go func() {
		defer wg.Done()
		ev := newTestNoticeModalEvent(t, guildID, customIDUpMessageModal, "UpTitle", "UpBody", "UpRemTitle", "UpRemBody")
		if err := handleNoticeMessageModalSubmit(true)(c, ev); err != nil {
			errCh <- err
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent operation failed: %v", err)
	}

	var got models.Guild
	if err := gdb.First(&got, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if got.LocaleOverride != discord.LocaleJapanese {
		t.Fatalf("expected LocaleOverride=ja in DB, got %q", got.LocaleOverride)
	}
	if cached := c.GuildLocaleOverride(context.Background(), guildID); cached != discord.LocaleJapanese {
		t.Fatalf("expected cached LocaleOverride=ja, got %q", cached)
	}
	if !got.Permissions[permRole].Enabled("message.pin") {
		t.Fatalf("expected role permission to be preserved, got %+v", got.Permissions)
	}
	if !got.LevelingDisabled {
		t.Fatalf("expected LevelingDisabled=true to be preserved")
	}
	if got.BumpEnabled {
		t.Fatalf("expected BumpEnabled=false to be preserved")
	}
	if got.UpMessageTitle != "UpTitle" || got.UpRemindMessage != "UpRemBody" {
		t.Fatalf("expected up notice messages to be preserved, got %+v", got)
	}
}
