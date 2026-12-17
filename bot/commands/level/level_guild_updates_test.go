package level

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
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

func setupConcurrentLevelDB(t *testing.T) (*components.Components, *gorm.DB) {
	t.Helper()
	if err := i18n.LoadLocales(filepath.Join("..", "..", "..", "locales")); err != nil {
		t.Fatalf("LoadLocales failed: %v", err)
	}
	dsn := filepath.Join(t.TempDir(), "level_concurrent.db") + "?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	for _, model := range []any{&models.User{}, &models.Guild{}, &models.Member{}} {
		if err := createSQLiteTable(gdb, model); err != nil {
			t.Fatalf("create table %T: %v", model, err)
		}
	}
	c := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	return c, gdb
}

func makeUpMessageModalEvent(t *testing.T, guildID snowflake.ID, message string) *events.ModalSubmitInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id":             "7200001",
		"application_id": "7200000",
		"type":           int(discord.InteractionTypeModalSubmit),
		"token":          "level-up-msg-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "7200002", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": "7200003", "username": "admin"},
			"roles":       []string{},
			"permissions": "8",
		},
		"data": map[string]any{
			"custom_id": "level:up_message_modal",
			"components": []map[string]any{
				{
					"type": int(discord.ComponentTypeActionRow),
					"components": []map[string]any{
						{"type": int(discord.ComponentTypeTextInput), "custom_id": "message", "value": message},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal modal: %v", err)
	}
	var msi discord.ModalSubmitInteraction
	if err := json.Unmarshal(payload, &msi); err != nil {
		t.Fatalf("unmarshal modal: %v", err)
	}
	client := &bot.Client{ApplicationID: snowflake.ID(7200000)}
	return &events.ModalSubmitInteractionCreate{
		GenericEvent:           events.NewGenericEvent(client, 0, 0),
		ModalSubmitInteraction: msi,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func makeChannelSubcommandEvent(
	t *testing.T,
	guildID snowflake.ID,
	group, subcommand string,
	channelID *snowflake.ID,
) *events.ApplicationCommandInteractionCreate {
	t.Helper()
	var opts []map[string]any
	resolved := map[string]any{}
	if channelID != nil {
		opts = append(opts, map[string]any{
			"name":  "channel",
			"type":  int(discord.ApplicationCommandOptionTypeChannel),
			"value": channelID.String(),
		})
		resolved["channels"] = map[string]any{
			channelID.String(): map[string]any{
				"id":   channelID.String(),
				"name": "chan",
				"type": int(discord.ChannelTypeGuildText),
			},
		}
	}

	payload, err := json.Marshal(map[string]any{
		"id":             "7200010",
		"application_id": "7200000",
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "level-chan-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "7200002", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": "7200003", "username": "admin"},
			"roles":       []string{},
			"permissions": "8",
		},
		"data": map[string]any{
			"id":   "7200011",
			"name": "level",
			"type": int(discord.ApplicationCommandTypeSlash),
			"options": []map[string]any{
				{
					"name": group,
					"type": int(discord.ApplicationCommandOptionTypeSubCommandGroup),
					"options": []map[string]any{
						{
							"name":    subcommand,
							"type":    int(discord.ApplicationCommandOptionTypeSubCommand),
							"options": opts,
						},
					},
				},
			},
			"resolved": resolved,
		},
	})
	if err != nil {
		t.Fatalf("marshal slash payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal slash payload: %v", err)
	}
	client := &bot.Client{ApplicationID: snowflake.ID(7200000)}
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func makeLevelRoleRemoveEvent(
	t *testing.T,
	client *bot.Client,
	guildID, callerID snowflake.ID,
	levelNum int,
) *events.ApplicationCommandInteractionCreate {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id":             "7200020",
		"application_id": client.ApplicationID.String(),
		"type":           int(discord.InteractionTypeApplicationCommand),
		"token":          "level-role-rm-token",
		"version":        1,
		"guild_id":       guildID.String(),
		"locale":         "en-US",
		"channel":        map[string]any{"id": "7200002", "type": 0},
		"member": map[string]any{
			"user":        map[string]any{"id": callerID.String(), "username": "owner"},
			"roles":       []string{},
			"permissions": strconv.FormatInt(int64(discord.PermissionsAll), 10),
		},
		"data": map[string]any{
			"id":   "7200021",
			"name": "level",
			"type": int(discord.ApplicationCommandTypeSlash),
			"options": []map[string]any{
				{
					"name": "role",
					"type": int(discord.ApplicationCommandOptionTypeSubCommandGroup),
					"options": []map[string]any{
						{
							"name": "remove",
							"type": int(discord.ApplicationCommandOptionTypeSubCommand),
							"options": []map[string]any{
								{
									"name":  "level",
									"type":  int(discord.ApplicationCommandOptionTypeInt),
									"value": levelNum,
								},
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal role remove payload: %v", err)
	}
	var aci discord.ApplicationCommandInteraction
	if err := json.Unmarshal(payload, &aci); err != nil {
		t.Fatalf("unmarshal role remove payload: %v", err)
	}
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: aci,
		Respond: func(_ discord.InteractionResponseType, _ discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			return nil
		},
	}
}

func TestLevelScalarHandlers_TargetedUpdates_NullAndEmptySlice(t *testing.T) {
	c, gdb := setupConcurrentLevelDB(t)
	guildID := snowflake.ID(90001)
	chanID := snowflake.ID(90010)
	permRole := snowflake.ID(90020)

	var p permissions.Permission
	p.Set("level.rank", true)
	if err := gdb.Create(&models.Guild{
		ID:                    guildID,
		Name:                  "LevelScalarGuild",
		LocaleOverride:        discord.LocaleEnglishUS,
		Permissions:           map[snowflake.ID]permissions.Permission{permRole: p},
		RemindCount:           9,
		BumpEnabled:           true,
		LevelUpExcludeChannel: []snowflake.ID{chanID},
	}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	var mu sync.Mutex
	var guildUpdateSQLs []string
	if err := gdb.Callback().Update().After("gorm:update").Register("test_capture_level_scalar_updates", func(tx *gorm.DB) {
		if tx.Statement.Table == "guilds" {
			mu.Lock()
			guildUpdateSQLs = append(guildUpdateSQLs, tx.Statement.SQL.String())
			mu.Unlock()
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() { _ = gdb.Callback().Update().Remove("test_capture_level_scalar_updates") }()

	// 1. upMessageModalHandler
	if err := upMessageModalHandler(c, makeUpMessageModalEvent(t, guildID, "Congrats {user}!")); err != nil {
		t.Fatalf("upMessageModalHandler: %v", err)
	}

	// 2. upMessageChannelHandler: set then clear to NULL.
	if err := upMessageChannelHandler(c, makeChannelSubcommandEvent(t, guildID, "up", "message-channel", &chanID)); err != nil {
		t.Fatalf("upMessageChannelHandler(set): %v", err)
	}
	var mid models.Guild
	if err := gdb.First(&mid, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild after set: %v", err)
	}
	if mid.LevelUpChannel == nil || *mid.LevelUpChannel != chanID {
		t.Fatalf("expected LevelUpChannel=%s, got %v", chanID, mid.LevelUpChannel)
	}

	if err := upMessageChannelHandler(c, makeChannelSubcommandEvent(t, guildID, "up", "message-channel", nil)); err != nil {
		t.Fatalf("upMessageChannelHandler(clear): %v", err)
	}

	// 3. excludeChannelClearHandler: clear slice to empty [].
	if err := excludeChannelClearHandler(c, makeChannelSubcommandEvent(t, guildID, "exclude-channel", "clear", nil)); err != nil {
		t.Fatalf("excludeChannelClearHandler: %v", err)
	}

	for _, sqlStr := range guildUpdateSQLs {
		for _, forbidden := range []string{"permissions", "locale_override", "remind_count", "bump_enabled"} {
			if strings.Contains(sqlStr, forbidden) {
				t.Fatalf("expected targeted level UPDATE not to touch %q, got SQL: %s", forbidden, sqlStr)
			}
		}
	}

	var got models.Guild
	if err := gdb.First(&got, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild: %v", err)
	}
	if got.LevelUpMessage != "Congrats {user}!" {
		t.Fatalf("expected LevelUpMessage updated, got %q", got.LevelUpMessage)
	}
	if got.LevelUpChannel != nil {
		t.Fatalf("expected LevelUpChannel=nil after clear, got %v", *got.LevelUpChannel)
	}
	if len(got.LevelUpExcludeChannel) != 0 {
		t.Fatalf("expected empty LevelUpExcludeChannel after clear, got %v", got.LevelUpExcludeChannel)
	}
	if got.LocaleOverride != discord.LocaleEnglishUS || got.RemindCount != 9 || !got.BumpEnabled || !got.Permissions[permRole].Enabled("level.rank") {
		t.Fatalf("unrelated guild columns were clobbered: %+v", got)
	}
}

func TestLevelJSONHandlers_ConcurrentExcludeChannelsAndRoles(t *testing.T) {
	c, gdb := setupConcurrentLevelDB(t)
	guildID := snowflake.ID(91001)
	ownerID := snowflake.ID(91002)
	botID := snowflake.ID(999000)
	permRole := snowflake.ID(91003)

	var p permissions.Permission
	p.Set("level.rank", true)
	if err := gdb.Create(&models.Guild{
		ID:             guildID,
		Name:           "LevelJSONGuild",
		LocaleOverride: discord.LocaleEnglishUS,
		Permissions:    map[snowflake.ID]permissions.Permission{permRole: p},
		RemindCount:    4,
	}).Error; err != nil {
		t.Fatalf("create guild: %v", err)
	}

	client := newMockRestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{}`), nil
	}))
	client.Caches.SetSelfUser(discord.OAuth2User{ID: botID})
	client.Caches.AddGuild(discord.CacheGuild{Guild: discord.Guild{ID: guildID, OwnerID: ownerID}})
	botRole := discord.Role{ID: snowflake.ID(91099), GuildID: guildID, Name: "BotRole", Position: 50}
	client.Caches.AddMember(discord.Member{GuildID: guildID, User: discord.User{ID: botID}, RoleIDs: []snowflake.ID{botRole.ID}})
	client.Caches.AddRole(discord.Role{ID: guildID, GuildID: guildID, Name: "@everyone", Position: 0})
	client.Caches.AddRole(botRole)

	const count = 8
	chanIDs := make([]snowflake.ID, count)
	roles := make([]discord.Role, count)
	for i := range count {
		chanIDs[i] = snowflake.ID(92000 + i)
		roles[i] = discord.Role{
			ID:       snowflake.ID(93000 + i),
			GuildID:  guildID,
			Name:     "LvRole" + strconv.Itoa(i+1),
			Position: i + 1,
		}
		client.Caches.AddRole(roles[i])
	}

	// Phase 1: Concurrent exclude-channel add, role set, and locale_override update.
	var wg sync.WaitGroup
	errCh := make(chan error, count*2+1)

	for i := range count {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			id := chanIDs[idx]
			if err := excludeChannelAddHandler(c, makeChannelSubcommandEvent(t, guildID, "exclude-channel", "add", &id)); err != nil {
				errCh <- err
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			ev, _ := makeLevelRoleSetEvent(t, client, guildID, ownerID, nil, discord.PermissionsAll, idx+1, roles[idx])
			if err := roleSetHandler(c, ev); err != nil {
				errCh <- err
			}
		}(i)
	}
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
		t.Fatalf("concurrent phase 1 failed: %v", err)
	}

	var mid models.Guild
	if err := gdb.First(&mid, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild after phase 1: %v", err)
	}
	if len(mid.LevelUpExcludeChannel) != count {
		t.Fatalf("expected %d excluded channels, got %d: %v", count, len(mid.LevelUpExcludeChannel), mid.LevelUpExcludeChannel)
	}
	for _, id := range chanIDs {
		if !slices.Contains(mid.LevelUpExcludeChannel, id) {
			t.Fatalf("missing excluded channel %s after concurrent adds", id)
		}
	}
	if len(mid.LevelRole) != count {
		t.Fatalf("expected %d level roles, got %d: %v", count, len(mid.LevelRole), mid.LevelRole)
	}
	for i := range count {
		if mid.LevelRole[i+1] != roles[i].ID {
			t.Fatalf("expected LevelRole[%d]=%s, got %s", i+1, roles[i].ID, mid.LevelRole[i+1])
		}
	}
	if mid.LocaleOverride != discord.LocaleJapanese || mid.RemindCount != 4 || !mid.Permissions[permRole].Enabled("level.rank") {
		t.Fatalf("unrelated columns clobbered: locale=%q remind_count=%d perms=%+v", mid.LocaleOverride, mid.RemindCount, mid.Permissions)
	}

	// Phase 2: Concurrent exclude-channel remove and role remove for first half.
	errCh2 := make(chan error, count)
	for i := range count / 2 {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			id := chanIDs[idx]
			if err := excludeChannelRemoveHandler(c, makeChannelSubcommandEvent(t, guildID, "exclude-channel", "remove", &id)); err != nil {
				errCh2 <- err
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			ev := makeLevelRoleRemoveEvent(t, client, guildID, ownerID, idx+1)
			if err := roleRemoveHandler(c, ev); err != nil {
				errCh2 <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh2)
	for err := range errCh2 {
		t.Fatalf("concurrent phase 2 failed: %v", err)
	}

	var after models.Guild
	if err := gdb.First(&after, "id = ?", guildID).Error; err != nil {
		t.Fatalf("reload guild after phase 2: %v", err)
	}
	if len(after.LevelUpExcludeChannel) != count/2 {
		t.Fatalf("expected %d remaining excluded channels, got %d: %v", count/2, len(after.LevelUpExcludeChannel), after.LevelUpExcludeChannel)
	}
	for i := count / 2; i < count; i++ {
		if !slices.Contains(after.LevelUpExcludeChannel, chanIDs[i]) {
			t.Fatalf("expected remaining channel %s to be preserved", chanIDs[i])
		}
	}
	if len(after.LevelRole) != count/2 {
		t.Fatalf("expected %d remaining level roles, got %d: %v", count/2, len(after.LevelRole), after.LevelRole)
	}
	for i := count / 2; i < count; i++ {
		if after.LevelRole[i+1] != roles[i].ID {
			t.Fatalf("expected remaining LevelRole[%d]=%s, got %s", i+1, roles[i].ID, after.LevelRole[i+1])
		}
	}
}
