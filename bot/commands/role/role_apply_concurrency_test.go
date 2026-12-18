package role

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
	"github.com/sabafly/gobot/internal/permissions"
)

func setupConcurrentRoleDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	dsn := filepath.Join(t.TempDir(), "role_concurrent.db") + "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	for _, model := range []any{
		&models.User{},
		&models.Guild{},
		&models.Member{},
		&models.RolePanel{},
		&models.RolePanelEdit{},
		&models.RolePanelPlaced{},
	} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("create table %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func makeApplyChangeEvent(
	t *testing.T,
	client *bot.Client,
	guildID, userID snowflake.ID,
	editID uuid.UUID,
	respond func(discord.InteractionResponseType, discord.InteractionResponseData, ...rest.RequestOpt) error,
) *events.ComponentInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id":             "7500001",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeComponent),
		"token":          "apply-change-token",
		"version":        1,
		"locale":         "en-US",
		"guild_id":       guildID.String(),
		"channel": map[string]any{
			"id":   "7500002",
			"type": 0,
		},
		"message": map[string]any{
			"id":         "7500003",
			"channel_id": "7500002",
		},
		"member": map[string]any{
			"user": map[string]any{
				"id":       userID.String(),
				"username": "admin",
			},
			"roles":       []string{},
			"permissions": "8",
		},
		"data": map[string]any{
			"custom_id":      fmt.Sprintf("role:panel_edit_component:apply_change:%s", editID.String()),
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
	return &events.ComponentInteractionCreate{
		GenericEvent:         events.NewGenericEvent(client, 0, 0),
		ComponentInteraction: ci,
		Respond:              respond,
	}
}

func TestRoleApplyChange_ConcurrentAndRateLimit(t *testing.T) {
	c, gdb := setupConcurrentRoleDB(t)
	guildID := snowflake.ID(70001)
	userID := snowflake.ID(70002)
	botID := snowflake.ID(70099)
	permRole := snowflake.ID(70010)
	panelRole := snowflake.ID(70020)

	var p permissions.Permission
	p.Set("role.panel.edit", true)
	if err := gdb.Create(&models.Guild{
		ID:             guildID,
		Name:           "RoleApplyGuild",
		LocaleOverride: discord.LocaleEnglishUS,
		Permissions:    map[snowflake.ID]permissions.Permission{permRole: p},
		RemindCount:    12,
	}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	panelID := uuid.New()
	editID := uuid.New()
	if err := gdb.Create(&models.RolePanel{
		ID:      panelID,
		GuildID: guildID,
		Name:    "TestPanel",
		Roles:   []models.Role{{ID: panelRole, Name: "Member"}},
	}).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	if err := gdb.Create(&models.RolePanelEdit{
		ID:       editID,
		GuildID:  guildID,
		ParentID: panelID,
	}).Error; err != nil {
		t.Fatalf("create panel edit: %v", err)
	}

	client := newRoleTestClient(botID, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{}`), nil
	}))

	var sqlMu sync.Mutex
	var guildUpdateSQLs []string
	if err := gdb.Callback().Update().After("gorm:update").Register("test_capture_role_apply_updates", func(tx *gorm.DB) {
		if tx.Statement.Table == "guilds" {
			sqlMu.Lock()
			guildUpdateSQLs = append(guildUpdateSQLs, tx.Statement.SQL.String())
			sqlMu.Unlock()
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() { _ = gdb.Callback().Update().Remove("test_capture_role_apply_updates") }()

	// Access underlying PComponentHandler directly so errors.Error is returned directly (not swallowed into embed).
	cmd := buildCommand().SetComponent(c)
	pHandler := cmd.ComponentHandlers["role:panel_edit_component"]

	const attempts = 5
	var succeeded atomic.Int32
	var rateLimited atomic.Int32
	var wg sync.WaitGroup
	errCh := make(chan error, attempts)

	for range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var respType discord.InteractionResponseType
			ev := makeApplyChangeEvent(t, client, guildID, userID, editID, func(rt discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
				respType = rt
				return nil
			})
			if err := pHandler.Handler()(c, ev); err != nil {
				errCh <- err
				return
			}
			switch respType {
			case discord.InteractionResponseTypeUpdateMessage:
				succeeded.Add(1)
			case discord.InteractionResponseTypeCreateMessage:
				rateLimited.Add(1)
			default:
				errCh <- fmt.Errorf("unexpected response type: %v", respType)
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("unexpected error during concurrent apply_change: %v", err)
	}

	if succeeded.Load() != 3 || rateLimited.Load() != 2 {
		t.Fatalf("expected 3 succeeded and 2 rate-limited, got succeeded=%d rateLimited=%d", succeeded.Load(), rateLimited.Load())
	}

	var got models.Guild
	if err := gdb.First(&got, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if len(got.RolePanelEditTimes) != 3 {
		t.Fatalf("expected 3 RolePanelEditTimes entries, got %d", len(got.RolePanelEditTimes))
	}
	if got.LocaleOverride != discord.LocaleEnglishUS || got.RemindCount != 12 || !got.Permissions[permRole].Enabled("role.panel.edit") {
		t.Fatalf("unrelated guild columns were clobbered: locale=%q remind_count=%d perms=%+v", got.LocaleOverride, got.RemindCount, got.Permissions)
	}

	for _, sqlStr := range guildUpdateSQLs {
		if strings.Contains(sqlStr, "permissions") || strings.Contains(sqlStr, "locale_override") || strings.Contains(sqlStr, "remind_count") {
			t.Fatalf("expected role_panel_edit_times update not to touch unrelated columns, got SQL: %s", sqlStr)
		}
		if !strings.Contains(sqlStr, "role_panel_edit_times") {
			t.Fatalf("expected guild UPDATE to target role_panel_edit_times, got SQL: %s", sqlStr)
		}
	}
}

func TestRoleApplyChange_PropagatesDBWriteError(t *testing.T) {
	c, gdb := setupConcurrentRoleDB(t)
	guildID := snowflake.ID(70005)
	userID := snowflake.ID(70006)
	botID := snowflake.ID(70099)
	panelRole := snowflake.ID(70021)

	if err := gdb.Create(&models.Guild{ID: guildID, Name: "ErrGuild"}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}
	panelID := uuid.New()
	editID := uuid.New()
	if err := gdb.Create(&models.RolePanel{
		ID:      panelID,
		GuildID: guildID,
		Name:    "ErrPanel",
		Roles:   []models.Role{{ID: panelRole, Name: "Member"}},
	}).Error; err != nil {
		t.Fatalf("create panel: %v", err)
	}
	if err := gdb.Create(&models.RolePanelEdit{
		ID:       editID,
		GuildID:  guildID,
		ParentID: panelID,
	}).Error; err != nil {
		t.Fatalf("create edit: %v", err)
	}

	injectedErr := stderrors.New("simulated guild update failure")
	if err := gdb.Callback().Update().Before("gorm:update").Register("test_fail_guild_update", func(tx *gorm.DB) {
		if tx.Statement.Table == "guilds" {
			_ = tx.AddError(injectedErr)
		}
	}); err != nil {
		t.Fatalf("register fail callback: %v", err)
	}
	defer func() { _ = gdb.Callback().Update().Remove("test_fail_guild_update") }()

	client := newRoleTestClient(botID, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{}`), nil
	}))

	cmd := buildCommand().SetComponent(c)
	pHandler := cmd.ComponentHandlers["role:panel_edit_component"]

	var responded bool
	ev := makeApplyChangeEvent(t, client, guildID, userID, editID, func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
		responded = true
		return nil
	})
	err := pHandler.Handler()(c, ev)
	if err == nil {
		t.Fatalf("expected DB write error to be propagated, got nil")
	}
	if !stderrors.Is(err, injectedErr) && !strings.Contains(err.Error(), injectedErr.Error()) {
		t.Fatalf("expected error wrapping %q, got: %v", injectedErr, err)
	}
	if responded {
		t.Fatalf("expected handler not to send success response after DB write failure")
	}
}
