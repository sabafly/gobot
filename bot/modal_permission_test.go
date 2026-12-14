package bot_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	betCmd "github.com/sabafly/gobot/bot/commands/bet"
	currencyCmd "github.com/sabafly/gobot/bot/commands/currency"
	levelCmd "github.com/sabafly/gobot/bot/commands/level"
	messageCmd "github.com/sabafly/gobot/bot/commands/message"
	roleCmd "github.com/sabafly/gobot/bot/commands/role"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

func createModalTestSQLiteTable(db *gorm.DB, model any) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		return err
	}
	tableName := stmt.Schema.Table
	var columns []string
	var pks []string
	for _, field := range stmt.Schema.Fields {
		if field.DBName == "" {
			continue
		}
		colType := "TEXT"
		switch field.GORMDataType {
		case "int", "uint":
			colType = "INTEGER"
		case "float":
			colType = "REAL"
		case "time":
			colType = "DATETIME"
		}
		if field.PrimaryKey {
			pks = append(pks, fmt.Sprintf("`%s`", field.DBName))
		}
		columns = append(columns, fmt.Sprintf("`%s` %s", field.DBName, colType))
	}
	var pkConstraint string
	if len(pks) > 0 {
		pkConstraint = fmt.Sprintf(", PRIMARY KEY (%s)", strings.Join(pks, ", "))
	}
	query := fmt.Sprintf("CREATE TABLE `%s` (%s%s)", tableName, strings.Join(columns, ", "), pkConstraint)
	return db.Exec(query).Error
}

func setupModalPermissionEnv(t *testing.T) (*components.Components, *gorm.DB, *bot.Client) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "locales")); err != nil {
		t.Fatalf("failed to load locales: %v", err)
	}

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to open sqlite DB: %v", err)
	}

	for _, model := range []any{
		&models.Guild{},
		&models.Member{},
		&models.CurrencyTaxConfig{},
		&models.RolePanel{},
		&models.RolePanelEdit{},
		&models.MessagePin{},
		&models.MessageRemind{},
	} {
		if err := createModalTestSQLiteTable(gdb, model); err != nil {
			t.Fatalf("failed to create table for %T: %v", model, err)
		}
	}

	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	client := &bot.Client{
		Caches: cache.New(cache.WithCaches(cache.FlagRoles)),
	}
	return c, gdb, client
}

func dispatchModalSubmit(
	t *testing.T,
	c *components.Components,
	client *bot.Client,
	guildID snowflake.ID,
	userID snowflake.ID,
	perms discord.Permissions,
	customID string,
	modalComponents []map[string]any,
) (bool, discord.InteractionResponseType, discord.MessageCreate) {
	t.Helper()

	payload := map[string]any{
		"type":     discord.InteractionTypeModalSubmit,
		"id":       "1000001",
		"guild_id": guildID.String(),
		"locale":   "en-US",
		"channel":  map[string]any{"id": "555001", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": userID.String(), "username": "testuser"},
			"permissions": strconv.FormatInt(int64(perms), 10),
		},
		"data": map[string]any{
			"custom_id":  customID,
			"components": modalComponents,
		},
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("failed to marshal modal payload: %v", err)
	}
	interaction, err := discord.UnmarshalInteraction(raw)
	if err != nil {
		t.Fatalf("failed to unmarshal modal interaction: %v", err)
	}

	var responded bool
	var respType discord.InteractionResponseType
	var msg discord.MessageCreate
	e := &events.InteractionCreate{
		GenericEvent: events.NewGenericEvent(client, 0, 0),
		Interaction:  interaction,
		Respond: func(rt discord.InteractionResponseType, data discord.InteractionResponseData, opts ...rest.RequestOpt) error {
			responded = true
			respType = rt
			if mc, ok := data.(discord.MessageCreate); ok {
				msg = mc
			}
			return nil
		},
	}

	c.OnEvent()(e)
	return responded, respType, msg
}

func TestPrivilegedModals_RejectUnauthorizedSubmissions(t *testing.T) {
	c, gdb, client := setupModalPermissionEnv(t)

	guildID := snowflake.ID(70001)
	userID := snowflake.ID(80001)

	if err := gdb.Create(&models.Guild{
		ID:             guildID,
		Name:           "TestGuild",
		LevelUpMessage: "original-level-up-msg",
	}).Error; err != nil {
		t.Fatalf("failed to seed guild: %v", err)
	}

	lvl := levelCmd.Command(c)
	cur := currencyCmd.Command(c)
	rol := roleCmd.Command(c)
	msg := messageCmd.Command(c)
	bet := betCmd.Command(c)

	for _, cmd := range []components.Command{lvl, cur, rol, msg, bet} {
		c.AddCommand(cmd)
		cmd.RegisterRoutes(c.Router())
	}

	// 1. Unauthorized level:up_message_modal submission must be denied and leave Guild.LevelUpMessage unchanged.
	responded, respType, respMsg := dispatchModalSubmit(
		t, c, client, guildID, userID, 0,
		"level:up_message_modal",
		[]map[string]any{
			{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "message", "value": "pwned-level-up-msg"}}},
		},
	)
	if !responded || respType != discord.InteractionResponseTypeCreateMessage || !respMsg.Flags.Has(discord.MessageFlagEphemeral) {
		t.Fatalf("level:up_message_modal: expected ephemeral CreateMessage denial, got responded=%v type=%v flags=%v", responded, respType, respMsg.Flags)
	}
	var g models.Guild
	if err := gdb.First(&g, "id = ?", guildID).Error; err != nil {
		t.Fatalf("failed to reload guild: %v", err)
	}
	if g.LevelUpMessage != "original-level-up-msg" {
		t.Fatalf("expected Guild.LevelUpMessage to remain %q, got %q", "original-level-up-msg", g.LevelUpMessage)
	}

	// 2. Unauthorized currency:tax_setup_modal submission must be denied and create no CurrencyTaxConfig.
	responded, respType, respMsg = dispatchModalSubmit(
		t, c, client, guildID, userID, 0,
		"currency:tax_setup_modal",
		[]map[string]any{
			{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "min_points", "value": "100"}}},
			{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "brackets", "value": ""}}},
		},
	)
	if !responded || respType != discord.InteractionResponseTypeCreateMessage || !respMsg.Flags.Has(discord.MessageFlagEphemeral) {
		t.Fatalf("currency:tax_setup_modal: expected ephemeral CreateMessage denial, got responded=%v type=%v flags=%v", responded, respType, respMsg.Flags)
	}
	var taxCfg models.CurrencyTaxConfig
	if err := gdb.Where("guild_id = ?", guildID).First(&taxCfg).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected CurrencyTaxConfig not found after unauthorized modal submit, got err=%v cfg=%+v", err, taxCfg)
	}

	// 3. Unauthorized submissions to role, message, and bet privileged modals must also be denied.
	privilegedModals := []string{
		"role:panel_create_modal",
		"role:panel_edit_modal:change_name:00000000-0000-0000-0000-000000000001",
		"message:pin_create_modal",
		"message:remind_create_modal:1900000000",
		"bet:create_poll:test:0",
		"bet:create_race:test:0",
	}
	for _, customID := range privilegedModals {
		responded, respType, respMsg = dispatchModalSubmit(t, c, client, guildID, userID, 0, customID, []map[string]any{})
		if !responded || respType != discord.InteractionResponseTypeCreateMessage || !respMsg.Flags.Has(discord.MessageFlagEphemeral) {
			t.Errorf("%s: expected ephemeral CreateMessage denial, got responded=%v type=%v flags=%v", customID, responded, respType, respMsg.Flags)
		}
	}

	// 4. Authorized level:up_message_modal submission (with PermissionManageGuild) succeeds and updates DB.
	responded, respType, _ = dispatchModalSubmit(
		t, c, client, guildID, userID, discord.PermissionManageGuild,
		"level:up_message_modal",
		[]map[string]any{
			{"type": 1, "components": []map[string]any{{"type": 4, "custom_id": "message", "value": "authorized-level-up-msg"}}},
		},
	)
	if !responded || respType != discord.InteractionResponseTypeCreateMessage {
		t.Fatalf("authorized level:up_message_modal: expected CreateMessage response, got responded=%v type=%v", responded, respType)
	}
	if err := gdb.First(&g, "id = ?", guildID).Error; err != nil {
		t.Fatalf("failed to reload guild: %v", err)
	}
	if g.LevelUpMessage != "authorized-level-up-msg" {
		t.Fatalf("expected Guild.LevelUpMessage to be updated to %q, got %q", "authorized-level-up-msg", g.LevelUpMessage)
	}
}
