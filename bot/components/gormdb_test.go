package components_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/permissions"
)

type sqlCounterLogger struct {
	recordSQL bool
	count     atomic.Int64
	mu        sync.Mutex
	queries   []string
}

func (l *sqlCounterLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *sqlCounterLogger) Info(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Warn(context.Context, string, ...any)     {}
func (l *sqlCounterLogger) Error(context.Context, string, ...any)    {}
func (l *sqlCounterLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	l.count.Add(1)
	if !l.recordSQL {
		return
	}
	sql, _ := fc()
	l.mu.Lock()
	l.queries = append(l.queries, sql)
	l.mu.Unlock()
}

func (l *sqlCounterLogger) Reset() {
	l.count.Store(0)
	if !l.recordSQL {
		return
	}
	l.mu.Lock()
	l.queries = l.queries[:0]
	l.mu.Unlock()
}

func (l *sqlCounterLogger) Count() int64 {
	return l.count.Load()
}

func (l *sqlCounterLogger) Snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.queries))
	copy(out, l.queries)
	return out
}

type seededGormDBFixture struct {
	comp       *components.Components
	counter    *sqlCounterLogger
	guildID    snowflake.ID
	userID     snowflake.ID
	memberID   int
	positionID uuid.UUID
	orderID    uuid.UUID
	panelID    uuid.UUID
	pinID      uuid.UUID
	suffixID   uuid.UUID
	chinchiro  uuid.UUID
	wagerID    uuid.UUID
	optionID   uuid.UUID
}

func setupSeededGormDBFixture(tb testing.TB, recordSQL bool) *seededGormDBFixture {
	tb.Helper()

	counter := &sqlCounterLogger{recordSQL: recordSQL}
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: counter,
	})
	if err != nil {
		tb.Fatalf("failed to open sqlite DB: %v", err)
	}

	allModels := []any{
		&models.User{},
		&models.Guild{},
		&models.Member{},
		&models.FXPosition{},
		&models.FXOrder{},
		&models.RolePanel{},
		&models.RolePanelPlaced{},
		&models.RolePanelEdit{},
		&models.MessagePin{},
		&models.WordSuffix{},
		&models.ChinchiroSession{},
		&models.ChinchiroPlayer{},
		&models.BetSession{},
		&models.BetSessionOption{},
		&models.BetWager{},
	}
	for _, model := range allModels {
		if err := createSQLiteTable(gdb, model); err != nil {
			tb.Fatalf("failed to create sqlite table for %T: %v", model, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	userID := snowflake.ID(100001)
	guildID := snowflake.ID(200001)
	channelID := snowflake.ID(300001)
	roleID := snowflake.ID(400001)

	user := models.User{
		ID:        userID,
		Name:      "OwnerUser",
		Locale:    discord.LocaleJapanese,
		DMEnabled: true,
	}
	if err := gdb.Create(&user).Error; err != nil {
		tb.Fatalf("failed to seed user: %v", err)
	}

	var rolePerm permissions.Permission
	rolePerm.Set("level.rank", true)
	rolePerm.Set("debug.db", false)

	guild := models.Guild{
		ID:                    guildID,
		Name:                  "TestGuild",
		Locale:                discord.LocaleJapanese,
		OwnerID:               &userID,
		LevelUpExcludeChannel: []snowflake.ID{channelID, channelID + 1},
		LevelRole:             map[int]snowflake.ID{5: roleID, 10: roleID + 1},
		Permissions: map[snowflake.ID]permissions.Permission{
			roleID: rolePerm,
		},
		RolePanelEditTimes: []time.Time{now},
	}
	if err := gdb.Create(&guild).Error; err != nil {
		tb.Fatalf("failed to seed guild: %v", err)
	}

	var memberPerm permissions.Permission
	memberPerm.Set("ping", true)

	member := models.Member{
		ID:           1,
		GuildID:      guildID,
		UserID:       userID,
		Permission:   memberPerm,
		XP:           150,
		LastXP:       now,
		MessageCount: 10,
	}
	if err := gdb.Create(&member).Error; err != nil {
		tb.Fatalf("failed to seed member: %v", err)
	}

	pos := models.FXPosition{
		ID:            uuid.New(),
		UserID:        userID,
		GuildID:       guildID,
		Symbol:        "USDJPY",
		Direction:     models.FXPositionDirectionBuy,
		EntryPrice:    150.25,
		Margin:        1000,
		InitialMargin: 1000,
		Leverage:      10,
		CreatedAt:     now,
	}
	if err := gdb.Create(&pos).Error; err != nil {
		tb.Fatalf("failed to seed fx position: %v", err)
	}

	order := models.FXOrder{
		ID:          uuid.New(),
		UserID:      userID,
		GuildID:     guildID,
		Symbol:      "USDJPY",
		Direction:   models.FXPositionDirectionSell,
		OrderType:   "LIMIT",
		TargetPrice: 155.0,
		Margin:      500,
		Leverage:    5,
		CreatedAt:   now,
		ExecuteAt:   now,
	}
	if err := gdb.Create(&order).Error; err != nil {
		tb.Fatalf("failed to seed fx order: %v", err)
	}

	panel := models.RolePanel{
		ID:          uuid.New(),
		Name:        "Roles",
		Description: "Pick a role",
		Roles:       []models.Role{{ID: roleID, Name: "Member"}},
		UpdatedAt:   now,
		AppliedAt:   now,
		GuildID:     guildID,
	}
	if err := gdb.Create(&panel).Error; err != nil {
		tb.Fatalf("failed to seed role panel: %v", err)
	}

	placed := models.RolePanelPlaced{
		ID:          uuid.New(),
		ChannelID:   channelID,
		Type:        "button",
		Name:        panel.Name,
		Description: panel.Description,
		Roles:       panel.Roles,
		UpdatedAt:   now,
		GuildID:     guildID,
		RolePanelID: panel.ID,
	}
	if err := gdb.Create(&placed).Error; err != nil {
		tb.Fatalf("failed to seed role panel placement: %v", err)
	}

	panelEdit := models.RolePanelEdit{
		ID:        uuid.New(),
		ChannelID: channelID,
		GuildID:   guildID,
		ParentID:  panel.ID,
	}
	if err := gdb.Create(&panelEdit).Error; err != nil {
		tb.Fatalf("failed to seed role panel edit: %v", err)
	}

	pin := models.MessagePin{
		ID:        uuid.New(),
		GuildID:   guildID,
		ChannelID: channelID,
		Content:   "Pinned message",
		RateLimit: models.RateLimit{Limit: []time.Time{now.Add(-time.Minute)}},
	}
	if err := gdb.Create(&pin).Error; err != nil {
		tb.Fatalf("failed to seed message pin: %v", err)
	}

	suffix := models.WordSuffix{
		ID:      uuid.New(),
		Suffix:  "nya",
		GuildID: &guildID,
		OwnerID: userID,
		Rule:    "webhook",
	}
	if err := gdb.Create(&suffix).Error; err != nil {
		tb.Fatalf("failed to seed word suffix: %v", err)
	}

	chinchiroSession := models.ChinchiroSession{
		ID:         uuid.New(),
		GuildID:    guildID,
		ChannelID:  channelID,
		MessageID:  snowflake.ID(500001),
		HostUserID: userID,
		Bet:        100,
		State:      models.ChinchiroStateLobby,
		CreatedAt:  now,
	}
	if err := gdb.Create(&chinchiroSession).Error; err != nil {
		tb.Fatalf("failed to seed chinchiro session: %v", err)
	}

	chinchiroPlayer := models.ChinchiroPlayer{
		ID:        uuid.New(),
		SessionID: chinchiroSession.ID,
		UserID:    userID,
		IsHost:    true,
		CreatedAt: now,
	}
	if err := gdb.Create(&chinchiroPlayer).Error; err != nil {
		tb.Fatalf("failed to seed chinchiro player: %v", err)
	}

	betSession := models.BetSession{
		ID:        uuid.New(),
		GuildID:   guildID,
		ChannelID: channelID,
		OwnerID:   userID,
		Title:     "Test Poll",
		Mode:      models.BetModePoll,
		Status:    models.BetStatusVoting,
		Locale:    "ja",
	}
	if err := gdb.Create(&betSession).Error; err != nil {
		tb.Fatalf("failed to seed bet session: %v", err)
	}

	betOption := models.BetSessionOption{
		ID:        uuid.New(),
		SessionID: betSession.ID,
		Position:  0,
		Label:     "Option A",
	}
	if err := gdb.Create(&betOption).Error; err != nil {
		tb.Fatalf("failed to seed bet option: %v", err)
	}

	betWager := models.BetWager{
		ID:        uuid.New(),
		SessionID: betSession.ID,
		UserID:    userID,
		OptionID:  betOption.ID,
		Amount:    250,
	}
	if err := gdb.Create(&betWager).Error; err != nil {
		tb.Fatalf("failed to seed bet wager: %v", err)
	}

	comp := components.New(context.Background(), components.Config{}, &database.DB{DB: gdb})
	counter.Reset()

	return &seededGormDBFixture{
		comp:       comp,
		counter:    counter,
		guildID:    guildID,
		userID:     userID,
		memberID:   member.ID,
		positionID: pos.ID,
		orderID:    order.ID,
		panelID:    panel.ID,
		pinID:      pin.ID,
		suffixID:   suffix.ID,
		chinchiro:  chinchiroSession.ID,
		wagerID:    betWager.ID,
		optionID:   betOption.ID,
	}
}

func assertSQLCount(t *testing.T, name string, counter *sqlCounterLogger, want int) {
	t.Helper()
	got := counter.Snapshot()
	if len(got) != want {
		t.Errorf("%s: executed %d SQL statement(s), want %d:\n%v", name, len(got), want, got)
	}
}

func TestGormDB_SingleTableSQLCount(t *testing.T) {
	f := setupSeededGormDBFixture(t, true)

	t.Run("Member", func(t *testing.T) {
		f.counter.Reset()
		var rec models.Member
		if err := f.comp.GormDB().Where("guild_id = ? AND user_id = ?", f.guildID, f.userID).First(&rec).Error; err != nil {
			t.Fatalf("First failed: %v", err)
		}
		assertSQLCount(t, "Member.First", f.counter, 1)

		f.counter.Reset()
		var list []models.Member
		if err := f.comp.GormDB().Where("guild_id = ?", f.guildID).Find(&list).Error; err != nil {
			t.Fatalf("Find failed: %v", err)
		}
		assertSQLCount(t, "Member.Find", f.counter, 1)

		rec.MessageCount++
		f.counter.Reset()
		if err := f.comp.GormDB().Save(&rec).Error; err != nil {
			t.Fatalf("Save failed: %v", err)
		}
		assertSQLCount(t, "Member.Save", f.counter, 1)
	})

	t.Run("Guild", func(t *testing.T) {
		f.counter.Reset()
		var rec models.Guild
		if err := f.comp.GormDB().Where("id = ?", f.guildID).First(&rec).Error; err != nil {
			t.Fatalf("First failed: %v", err)
		}
		assertSQLCount(t, "Guild.First", f.counter, 1)

		f.counter.Reset()
		var list []models.Guild
		if err := f.comp.GormDB().Where("id = ?", f.guildID).Find(&list).Error; err != nil {
			t.Fatalf("Find failed: %v", err)
		}
		assertSQLCount(t, "Guild.Find", f.counter, 1)

		rec.RemindCount++
		f.counter.Reset()
		if err := f.comp.GormDB().Save(&rec).Error; err != nil {
			t.Fatalf("Save failed: %v", err)
		}
		assertSQLCount(t, "Guild.Save", f.counter, 1)
	})

	t.Run("FXPosition", func(t *testing.T) {
		f.counter.Reset()
		var rec models.FXPosition
		if err := f.comp.GormDB().Where("id = ?", f.positionID).First(&rec).Error; err != nil {
			t.Fatalf("First failed: %v", err)
		}
		assertSQLCount(t, "FXPosition.First", f.counter, 1)

		f.counter.Reset()
		var list []models.FXPosition
		if err := f.comp.GormDB().Find(&list).Error; err != nil {
			t.Fatalf("Find failed: %v", err)
		}
		assertSQLCount(t, "FXPosition.Find", f.counter, 1)

		rec.MarginCallNotified = true
		f.counter.Reset()
		if err := f.comp.GormDB().Save(&rec).Error; err != nil {
			t.Fatalf("Save failed: %v", err)
		}
		assertSQLCount(t, "FXPosition.Save", f.counter, 1)
	})

	t.Run("FXOrder", func(t *testing.T) {
		f.counter.Reset()
		var rec models.FXOrder
		if err := f.comp.GormDB().Where("id = ?", f.orderID).First(&rec).Error; err != nil {
			t.Fatalf("First failed: %v", err)
		}
		assertSQLCount(t, "FXOrder.First", f.counter, 1)

		f.counter.Reset()
		var list []models.FXOrder
		if err := f.comp.GormDB().Find(&list).Error; err != nil {
			t.Fatalf("Find failed: %v", err)
		}
		assertSQLCount(t, "FXOrder.Find", f.counter, 1)

		rec.TargetPrice = 156.0
		f.counter.Reset()
		if err := f.comp.GormDB().Save(&rec).Error; err != nil {
			t.Fatalf("Save failed: %v", err)
		}
		assertSQLCount(t, "FXOrder.Save", f.counter, 1)
	})

	t.Run("RolePanel", func(t *testing.T) {
		f.counter.Reset()
		var rec models.RolePanel
		if err := f.comp.GormDB().Where("id = ?", f.panelID).First(&rec).Error; err != nil {
			t.Fatalf("First failed: %v", err)
		}
		assertSQLCount(t, "RolePanel.First", f.counter, 1)

		f.counter.Reset()
		var list []models.RolePanel
		if err := f.comp.GormDB().Where("guild_id = ?", f.guildID).Find(&list).Error; err != nil {
			t.Fatalf("Find failed: %v", err)
		}
		assertSQLCount(t, "RolePanel.Find", f.counter, 1)

		rec.Description = "Updated description"
		f.counter.Reset()
		if err := f.comp.GormDB().Save(&rec).Error; err != nil {
			t.Fatalf("Save failed: %v", err)
		}
		assertSQLCount(t, "RolePanel.Save", f.counter, 1)
	})

	t.Run("MessagePin", func(t *testing.T) {
		f.counter.Reset()
		var rec models.MessagePin
		if err := f.comp.GormDB().Where("id = ?", f.pinID).First(&rec).Error; err != nil {
			t.Fatalf("First failed: %v", err)
		}
		assertSQLCount(t, "MessagePin.First", f.counter, 1)

		f.counter.Reset()
		var list []models.MessagePin
		if err := f.comp.GormDB().Where("guild_id = ?", f.guildID).Find(&list).Error; err != nil {
			t.Fatalf("Find failed: %v", err)
		}
		assertSQLCount(t, "MessagePin.Find", f.counter, 1)

		rec.Content = "Updated pin"
		f.counter.Reset()
		if err := f.comp.GormDB().Save(&rec).Error; err != nil {
			t.Fatalf("Save failed: %v", err)
		}
		assertSQLCount(t, "MessagePin.Save", f.counter, 1)
	})

	t.Run("WordSuffix", func(t *testing.T) {
		f.counter.Reset()
		var rec models.WordSuffix
		if err := f.comp.GormDB().Where("id = ?", f.suffixID).First(&rec).Error; err != nil {
			t.Fatalf("First failed: %v", err)
		}
		assertSQLCount(t, "WordSuffix.First", f.counter, 1)

		f.counter.Reset()
		var list []models.WordSuffix
		if err := f.comp.GormDB().Where("owner_id = ?", f.userID).Find(&list).Error; err != nil {
			t.Fatalf("Find failed: %v", err)
		}
		assertSQLCount(t, "WordSuffix.Find", f.counter, 1)

		rec.Suffix = "wan"
		f.counter.Reset()
		if err := f.comp.GormDB().Save(&rec).Error; err != nil {
			t.Fatalf("Save failed: %v", err)
		}
		assertSQLCount(t, "WordSuffix.Save", f.counter, 1)
	})
}

func TestGormDB_ExplicitPreloadHydratesAssociations(t *testing.T) {
	f := setupSeededGormDBFixture(t, false)

	t.Run("PreloadGuildOnMember", func(t *testing.T) {
		var members []models.Member
		if err := f.comp.GormDB().Preload("Guild").Where("user_id = ?", f.userID).Find(&members).Error; err != nil {
			t.Fatalf("Preload(Guild) failed: %v", err)
		}
		if len(members) != 1 {
			t.Fatalf("expected 1 member, got %d", len(members))
		}
		if members[0].Guild.ID != f.guildID || members[0].Guild.Name != "TestGuild" {
			t.Fatalf("expected Guild to be hydrated, got %+v", members[0].Guild)
		}
	})

	t.Run("PreloadPlayersOnChinchiroSession", func(t *testing.T) {
		var session models.ChinchiroSession
		if err := f.comp.GormDB().Preload("Players").Where("id = ?", f.chinchiro).First(&session).Error; err != nil {
			t.Fatalf("Preload(Players) failed: %v", err)
		}
		if len(session.Players) != 1 {
			t.Fatalf("expected 1 chinchiro player, got %d", len(session.Players))
		}
		if session.Players[0].UserID != f.userID || !session.Players[0].IsHost {
			t.Fatalf("expected Players to be hydrated, got %+v", session.Players[0])
		}
	})

	t.Run("PreloadOptionOnBetWager", func(t *testing.T) {
		var wager models.BetWager
		if err := f.comp.GormDB().Preload("Option").Where("id = ?", f.wagerID).First(&wager).Error; err != nil {
			t.Fatalf("Preload(Option) failed: %v", err)
		}
		if wager.Option.ID != f.optionID || wager.Option.Label != "Option A" {
			t.Fatalf("expected Option to be hydrated, got %+v", wager.Option)
		}
	})
}

func BenchmarkGormDB(b *testing.B) {
	f := setupSeededGormDBFixture(b, false)

	runBench := func(b *testing.B, fn func() error) {
		b.Helper()
		f.counter.Reset()
		b.ResetTimer()
		for range b.N {
			if err := fn(); err != nil {
				b.Fatalf("benchmark op failed: %v", err)
			}
		}
		b.StopTimer()
		queries := float64(f.counter.Count()) / float64(b.N)
		b.ReportMetric(queries, "queries/op")
	}

	b.Run("MemberFirst", func(b *testing.B) {
		runBench(b, func() error {
			var rec models.Member
			return f.comp.GormDB().Where("guild_id = ? AND user_id = ?", f.guildID, f.userID).First(&rec).Error
		})
	})

	b.Run("GuildFirst", func(b *testing.B) {
		runBench(b, func() error {
			var rec models.Guild
			return f.comp.GormDB().Where("id = ?", f.guildID).First(&rec).Error
		})
	})

	b.Run("FXPositionFind", func(b *testing.B) {
		runBench(b, func() error {
			var list []models.FXPosition
			return f.comp.GormDB().Find(&list).Error
		})
	})

	b.Run("FXOrderFind", func(b *testing.B) {
		runBench(b, func() error {
			var list []models.FXOrder
			return f.comp.GormDB().Find(&list).Error
		})
	})

	b.Run("RolePanelFirst", func(b *testing.B) {
		runBench(b, func() error {
			var rec models.RolePanel
			return f.comp.GormDB().Where("id = ?", f.panelID).First(&rec).Error
		})
	})

	b.Run("MessagePinFirst", func(b *testing.B) {
		runBench(b, func() error {
			var rec models.MessagePin
			return f.comp.GormDB().Where("id = ?", f.pinID).First(&rec).Error
		})
	})

	b.Run("WordSuffixFind", func(b *testing.B) {
		runBench(b, func() error {
			var list []models.WordSuffix
			return f.comp.GormDB().Where("owner_id = ?", f.userID).Find(&list).Error
		})
	})

	b.Run("MemberReadAndSave", func(b *testing.B) {
		runBench(b, func() error {
			var rec models.Member
			if err := f.comp.GormDB().Where("guild_id = ? AND user_id = ?", f.guildID, f.userID).First(&rec).Error; err != nil {
				return err
			}
			rec.MessageCount++
			return f.comp.GormDB().Save(&rec).Error
		})
	})
}
