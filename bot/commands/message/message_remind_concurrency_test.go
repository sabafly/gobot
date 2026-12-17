package message

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

func makeRemindCreateModalEvent(
	t *testing.T,
	guildID, channelID, userID snowflake.ID,
	remindAt time.Time,
	name, content string,
) *events.ModalSubmitInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id":             "8800001",
		"application_id": "8800000",
		"type":           int(discord.InteractionTypeModalSubmit),
		"token":          "remind-modal-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel": map[string]any{
			"id":   channelID.String(),
			"type": 0,
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       userID.String(),
				"username": "tester",
			},
			"roles":       []string{},
			"permissions": "8",
		},
		"data": map[string]any{
			"custom_id": fmt.Sprintf("message:remind_create_modal:%d", remindAt.Unix()),
			"components": []map[string]any{
				{
					"type": int(discord.ComponentTypeActionRow),
					"components": []map[string]any{
						{"type": int(discord.ComponentTypeTextInput), "custom_id": "name", "value": name},
					},
				},
				{
					"type": int(discord.ComponentTypeActionRow),
					"components": []map[string]any{
						{"type": int(discord.ComponentTypeTextInput), "custom_id": "content", "value": content},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal remind modal: %v", err)
	}
	var msi discord.ModalSubmitInteraction
	if err := json.Unmarshal(payload, &msi); err != nil {
		t.Fatalf("unmarshal remind modal: %v", err)
	}
	client := &bot.Client{ApplicationID: snowflake.ID(8800000)}
	return &events.ModalSubmitInteractionCreate{
		GenericEvent:           events.NewGenericEvent(client, 0, 0),
		ModalSubmitInteraction: msi,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func TestRemindCreateModal_ConcurrentIncrementsPreserveUnrelatedColumns(t *testing.T) {
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}

	dsn := filepath.Join(t.TempDir(), "remind_concurrent.db") + "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}, &models.MessageRemind{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("create table %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})

	guildID := snowflake.ID(60001)
	channelID := snowflake.ID(60002)
	userID := snowflake.ID(60003)
	permRole := snowflake.ID(60004)
	const initialCount = 5
	const workers = 16

	var p permissions.Permission
	p.Set("message.remind.set", true)
	if err := gdb.Create(&models.Guild{
		ID:             guildID,
		Name:           "RemindGuild",
		LocaleOverride: discord.LocaleEnglishUS,
		Permissions:    map[snowflake.ID]permissions.Permission{permRole: p},
		RemindCount:    initialCount,
	}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	var sqlMu sync.Mutex
	var guildUpdateSQLs []string
	if err := gdb.Callback().Update().After("gorm:update").Register("test_capture_remind_updates", func(tx *gorm.DB) {
		if tx.Statement.Table == "guilds" {
			sqlMu.Lock()
			guildUpdateSQLs = append(guildUpdateSQLs, tx.Statement.SQL.String())
			sqlMu.Unlock()
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() { _ = gdb.Callback().Update().Remove("test_capture_remind_updates") }()

	cmd := buildCommand().SetComponent(c)
	modalHandler := cmd.ModalHandlers["message:remind_create_modal"].Handler()
	future := time.Now().Add(2 * time.Hour)

	var wg sync.WaitGroup
	errCh := make(chan error, workers+1)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ev := makeRemindCreateModalEvent(t, guildID, channelID, userID, future, fmt.Sprintf("r-%d", idx), fmt.Sprintf("body-%d", idx))
			if err := modalHandler(c, ev); err != nil {
				errCh <- err
			}
		}(i)
	}

	// Concurrently update locale_override while reminders are being created.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := c.SetGuildLocaleOverride(context.Background(), guildID, discord.LocaleJapanese); err != nil {
			errCh <- err
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent remind creation failed: %v", err)
	}

	var got models.Guild
	if err := gdb.First(&got, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if got.RemindCount != initialCount+workers {
		t.Fatalf("expected RemindCount=%d, got %d (lost increments)", initialCount+workers, got.RemindCount)
	}
	if got.LocaleOverride != discord.LocaleJapanese {
		t.Fatalf("expected LocaleOverride=ja to be preserved, got %q", got.LocaleOverride)
	}
	if !got.Permissions[permRole].Enabled("message.remind.set") {
		t.Fatalf("expected Permissions to be preserved, got %+v", got.Permissions)
	}

	var remindRows int64
	if err := gdb.Model(&models.MessageRemind{}).Where("guild_id = ?", guildID).Count(&remindRows).Error; err != nil {
		t.Fatalf("count reminds: %v", err)
	}
	if remindRows != workers {
		t.Fatalf("expected %d MessageRemind rows, got %d", workers, remindRows)
	}

	for _, sqlStr := range guildUpdateSQLs {
		if strings.Contains(sqlStr, "permissions") || strings.Contains(sqlStr, "locale_override") {
			t.Fatalf("expected remind_count update not to touch unrelated columns, got SQL: %s", sqlStr)
		}
		if !strings.Contains(sqlStr, "remind_count") {
			t.Fatalf("expected guild UPDATE to target remind_count, got SQL: %s", sqlStr)
		}
	}
}
