package play

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/database"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

var chinchiro_sessions = database.NewMemoryValues[uuid.UUID, *ChinchiroActiveSession](time.Minute * 15)

type ChinchiroActiveSession struct {
	ID uuid.UUID
}

func evaluateHand(dices []int) (string, int, int) {
	if len(dices) != 3 {
		return "目なし", 0, 0
	}
	sort.Ints(dices)
	d1, d2, d3 := dices[0], dices[1], dices[2]

	// Pinzoro: 1-1-1
	if d1 == 1 && d2 == 1 && d3 == 1 {
		return "ピンゾロ", 30, 5
	}

	// Zoro: 2-2-2 to 6-6-6
	if d1 == d2 && d2 == d3 {
		return fmt.Sprintf("ゾロ目 (%d)", d1), 20 + d1, 3
	}

	// Shigoro: 4-5-6
	if d1 == 4 && d2 == 5 && d3 == 6 {
		return "シゴロ", 10, 2
	}

	// Hifumi: 1-2-3
	if d1 == 1 && d2 == 2 && d3 == 3 {
		return "ヒフミ", -1, -2
	}

	// Point (目): two dice are same
	if d1 == d2 {
		return fmt.Sprintf("%dの目", d3), d3, 1
	}
	if d2 == d3 {
		return fmt.Sprintf("%dの目", d1), d1, 1
	}
	if d1 == d3 {
		return fmt.Sprintf("%dの目", d2), d2, 1
	}

	return "目なし", 0, 0
}

func getDiceStr(dices []int) string {
	runes := []string{"⚀", "⚁", "⚂", "⚃", "⚄", "⚅"}
	var sb strings.Builder
	for _, d := range dices {
		if d >= 1 && d <= 6 {
			sb.WriteString(runes[d-1] + " ")
		}
	}
	return strings.TrimSpace(sb.String())
}

func parseDices(s string) []int {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	res := make([]int, 0, len(parts))
	for _, p := range parts {
		v, err := strconv.Atoi(p)
		if err == nil {
			res = append(res, v)
		}
	}
	return res
}

func formatDices(d []int) string {
	parts := make([]string, len(d))
	for i, v := range d {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ",")
}

func ChinchiroPlayCommand(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	bet := int64(10)
	if betOpt, ok := event.SlashCommandInteractionData().OptInt("bet"); ok {
		bet = int64(betOpt)
	}

	points, _, err := currency.GetPoint(c, event.User().ID, *event.GuildID())
	if err != nil {
		return errors.NewError(err)
	}

	cName := currency.GetCurrencyName(c, *event.GuildID())
	if points < bet*5 {
		builder := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(fmt.Sprintf("⚠️ **%s不足**: 親（主催者）として開始するには、最大支払額（ベットの5倍 = %d %s）を支払えるだけの%sが必要です。（現在: %d %s）", cName, bet*5, cName, cName, points, cName)),
				).WithAccentColor(0xE74C3C),
			).
			AddFlags(discord.MessageFlagEphemeral)
		_ = discordutil.RespondMessage(event, builder)
		return nil
	}

	session := &models.ChinchiroSession{
		ID:         uuid.New(),
		GuildID:    *event.GuildID(),
		ChannelID:  event.Channel().ID(),
		MessageID:  0,
		HostUserID: event.User().ID,
		Bet:        bet,
		State:      models.ChinchiroStateLobby,
	}

	err = c.GormDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(session).Error; err != nil {
			return err
		}
		player := &models.ChinchiroPlayer{
			SessionID: session.ID,
			UserID:    event.User().ID,
			IsHost:    true,
		}
		return tx.Create(player).Error
	})
	if err != nil {
		return errors.NewError(err)
	}

	chinchiro_sessions.Set(session.ID, &ChinchiroActiveSession{ID: session.ID})

	var dbSession models.ChinchiroSession
	if err := c.GormDB().Preload("Players").Where("id = ?", session.ID).First(&dbSession).Error; err != nil {
		return errors.NewError(err)
	}

	msgBuilder := discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(ChinchiroMessage(c, &dbSession, event.Locale())...)

	err = discordutil.RespondMessage(event, msgBuilder)
	if err != nil {
		return errors.NewError(err)
	}

	// Update message ID in DB
	resp, err := event.Client().Rest.GetInteractionResponse(event.ApplicationID(), event.Token())
	if err == nil && resp != nil {
		c.GormDB().Model(&models.ChinchiroSession{}).Where("id = ?", session.ID).Update("message_id", resp.ID)
	}

	return nil
}

func ChinchiroMessage(c *components.Components, session *models.ChinchiroSession, locale discord.Locale) []discord.LayoutComponent {
	uuidStr := session.ID.String()

	// Sort players by CreatedAt to maintain stable display order as roles rotate
	sort.Slice(session.Players, func(i, j int) bool {
		return session.Players[i].CreatedAt.Before(session.Players[j].CreatedAt)
	})

	if session.State == models.ChinchiroStateLobby {
		var playersSB strings.Builder
		for idx, p := range session.Players {
			roleStr := ""
			if p.IsHost {
				roleStr = " (主催者/親)"
			}
			fmt.Fprintf(&playersSB, "%d. <@%s>%s\n", idx+1, p.UserID.String(), roleStr)
		}

		cName := currency.GetCurrencyName(c, session.GuildID)
		layoutCtx := i18n.BuildContext().
			WithText("currency_name", cName).
			WithText("currency", cName).
			WithText("bet", strconv.FormatInt(session.Bet, 10)).
			WithText("player_count", strconv.Itoa(len(session.Players))).
			WithText("players_list", strings.TrimSpace(playersSB.String())).
			WithText("host_mention", fmt.Sprintf("<@%s>", session.HostUserID.String())).
			WithText("uuid", uuidStr).
			WithCustomID("uuid", uuidStr)

		return layoutCtx.Translate(i18n.TranslateLayout(locale, "command.play.chinchiro.lobby"))
	}

	// For Active Game / Finished Game
	var statusSB strings.Builder
	var playersSB strings.Builder

	switch session.State {
	case models.ChinchiroStateHostRolling:
		rollsLeft := 3 - session.HostRollCount
		fmt.Fprintf(&statusSB, "👑 **親 (<@%s>) のロール順です**\n残りロール回数: **%d / 3**", session.HostUserID.String(), rollsLeft)
	case models.ChinchiroStateKidsRolling:
		kids := make([]models.ChinchiroPlayer, 0)
		for _, p := range session.Players {
			if !p.IsHost {
				kids = append(kids, p)
			}
		}
		if session.CurrentPlayerIndex < len(kids) {
			currentKid := kids[session.CurrentPlayerIndex]
			rollsLeft := 3 - currentKid.RollCount
			fmt.Fprintf(&statusSB, "子 (<@%s>) のロール順です\n残りロール回数: **%d / 3**", currentKid.UserID.String(), rollsLeft)
		}
	case models.ChinchiroStateFinished:
		statusSB.WriteString("🏁 **ゲーム終了！結果発表** 🏁")
	}

	// Compute results if finished
	var resultsMap map[snowflake.ID]int64
	if session.State == models.ChinchiroStateFinished {
		resultsMap = make(map[snowflake.ID]int64)
		// Check if host rolled instant result
		hostDices := parseDices(session.HostDices)
		_, _, hostMult := evaluateHand(hostDices)

		hostNet := int64(0)

		for _, p := range session.Players {
			if p.IsHost {
				continue
			}

			var kidNet int64
			if hostMult > 1 {
				// Host won instantly
				kidNet = -session.Bet
			} else if hostMult < 0 {
				// Host lost instantly
				kidNet = session.Bet * 2
			} else {
				// Normal comparison
				if p.Point > session.HostPoint {
					mult := 1
					if p.Point == 30 {
						mult = 5
					} else if p.Point > 20 {
						mult = 3
					} else if p.Point == 10 {
						mult = 2
					}
					kidNet = session.Bet * int64(mult)
				} else if p.Point < session.HostPoint {
					kidNet = -session.Bet
				} else {
					kidNet = 0
				}
			}
			resultsMap[p.UserID] = kidNet
			hostNet -= kidNet
		}
		resultsMap[session.HostUserID] = hostNet
	}

	// Host status
	hostDiceStr := "未ロール"
	if session.HostRollCount > 0 {
		hDices := parseDices(session.HostDices)
		hHand, _, _ := evaluateHand(hDices)
		hostDiceStr = fmt.Sprintf("%s [%s]", getDiceStr(hDices), hHand)
	}
	cName := currency.GetCurrencyName(c, session.GuildID)
	hostNetStr := ""
	if session.State == models.ChinchiroStateFinished {
		net := resultsMap[session.HostUserID]
		sign := "+"
		if net < 0 {
			sign = ""
		}
		hostNetStr = fmt.Sprintf(" (収支: **%s%d %s**)", sign, net, cName)
	}
	fmt.Fprintf(&playersSB, "👑 **親**: <@%s> -> **%s**%s\n", session.HostUserID.String(), hostDiceStr, hostNetStr)

	// Kids status
	for _, p := range session.Players {
		if p.IsHost {
			continue
		}
		kidDiceStr := "待機中"
		if p.RollCount > 0 {
			kDices := parseDices(p.Dices)
			kHand, _, _ := evaluateHand(kDices)
			kidDiceStr = fmt.Sprintf("%s [%s]", getDiceStr(kDices), kHand)
		} else {
			// Find if this kid is currently active
			kids := make([]models.ChinchiroPlayer, 0)
			for _, op := range session.Players {
				if !op.IsHost {
					kids = append(kids, op)
				}
			}
			if session.State == models.ChinchiroStateKidsRolling && session.CurrentPlayerIndex < len(kids) && kids[session.CurrentPlayerIndex].UserID == p.UserID {
				kidDiceStr = "👉 ロールしてください"
			}
		}
		kidNetStr := ""
		if session.State == models.ChinchiroStateFinished {
			net := resultsMap[p.UserID]
			sign := "+"
			if net < 0 {
				sign = ""
			}
			kidNetStr = fmt.Sprintf(" (収支: **%s%d %s**)", sign, net, cName)
		}
		fmt.Fprintf(&playersSB, "子: <@%s> -> **%s**%s\n", p.UserID.String(), kidDiceStr, kidNetStr)
	}

	layoutCtx := i18n.BuildContext().
		WithText("game_status", strings.TrimSpace(statusSB.String())).
		WithText("players_status", strings.TrimSpace(playersSB.String())).
		WithText("uuid", uuidStr).
		WithCustomID("uuid", uuidStr)

	layoutKey := "command.play.chinchiro.game"
	if session.State == models.ChinchiroStateFinished {
		layoutKey = "command.play.chinchiro.finished"
	}

	return layoutCtx.Translate(i18n.TranslateLayout(locale, layoutKey))
}

var (
	errChinchiroNotInLobby    = errors.New("chinchiro session not in lobby")
	errChinchiroAlreadyJoined = errors.New("chinchiro already joined")
	errChinchiroNotHost       = errors.New("chinchiro not host")
	errChinchiroNotEnoughKids = errors.New("chinchiro not enough players")
	errChinchiroNotRollable   = errors.New("chinchiro session not in rollable state")
	errChinchiroNotHostTurn   = errors.New("chinchiro not host turn")
	errChinchiroNotPlayerTurn = errors.New("chinchiro not player turn")

	rollChinchiroDices = func() []int {
		return []int{rand.IntN(6) + 1, rand.IntN(6) + 1, rand.IntN(6) + 1}
	}
)

func ChinchiroJoinHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID(), ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	sessionID, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}

	var sessionBet int64
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var session models.ChinchiroSession
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Preload("Players").
			Where("id = ?", sessionID).
			First(&session).Error; err != nil {
			return err
		}
		sessionBet = session.Bet

		if session.State != models.ChinchiroStateLobby {
			return errChinchiroNotInLobby
		}

		// Check if already joined
		for _, p := range session.Players {
			if p.UserID == event.User().ID {
				return errChinchiroAlreadyJoined
			}
		}

		// Atomically deduct points before joining player
		if err := currency.DeductPointTx(tx, event.User().ID, *event.GuildID(), session.Bet); err != nil {
			return err
		}

		player := &models.ChinchiroPlayer{
			SessionID: session.ID,
			UserID:    event.User().ID,
			IsHost:    false,
		}
		return tx.Create(player).Error
	})
	if txErr != nil {
		if errors.Is(txErr, gorm.ErrRecordNotFound) {
			return respondSessionNotFound(event)
		}
		if errors.Is(txErr, errChinchiroNotInLobby) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ すでにゲームが開始されているか、終了しています。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errChinchiroAlreadyJoined) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ すでにこのロビーに参加しています。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, currency.ErrInsufficientPoints) {
			points, _, _ := currency.GetPoint(c, event.User().ID, *event.GuildID())
			cName := currency.GetCurrencyName(c, *event.GuildID())
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(fmt.Sprintf("⚠️ **%s不足**: 参加するには %d %s 必要です。（現在: %d %s）", cName, sessionBet, cName, points, cName)),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	// Fetch updated session
	var dbSession models.ChinchiroSession
	if err := c.GormDB().Preload("Players").Where("id = ?", sessionID).First(&dbSession).Error; err != nil {
		return errors.NewError(err)
	}

	msgUpdate := discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(ChinchiroMessage(c, &dbSession, event.Locale())...).
		BuildUpdate()

	_ = event.UpdateMessage(msgUpdate)
	return nil
}

func ChinchiroStartHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID(), ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	sessionID, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}

	var maxLiability int64
	var hostUserID snowflake.ID
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var session models.ChinchiroSession
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Preload("Players").
			Where("id = ?", sessionID).
			First(&session).Error; err != nil {
			return err
		}

		if session.HostUserID != event.User().ID {
			return errChinchiroNotHost
		}

		if session.State != models.ChinchiroStateLobby {
			return errChinchiroNotInLobby
		}

		if len(session.Players) < 2 {
			return errChinchiroNotEnoughKids
		}

		// Verify Host has enough points to cover max liability: bet * 5 * num_kids
		numKids := int64(len(session.Players) - 1)
		maxLiability = session.Bet * 5 * numKids
		hostUserID = session.HostUserID

		res := tx.Model(&models.ChinchiroSession{}).
			Where("id = ? AND state = ?", sessionID, models.ChinchiroStateLobby).
			Update("state", models.ChinchiroStateHostRolling)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errChinchiroNotInLobby
		}

		return currency.DeductPointTx(tx, session.HostUserID, *event.GuildID(), maxLiability)
	})
	if txErr != nil {
		if errors.Is(txErr, gorm.ErrRecordNotFound) {
			return respondSessionNotFound(event)
		}
		if errors.Is(txErr, errChinchiroNotHost) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ 主催者（親）のみがゲームを開始できます。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errChinchiroNotInLobby) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ すでにゲームが開始されているか、終了しています。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errChinchiroNotEnoughKids) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ ゲームを開始するには、主催者以外に最低1名以上の参加者が必要です。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, currency.ErrInsufficientPoints) {
			points, _, _ := currency.GetPoint(c, hostUserID, *event.GuildID())
			cName := currency.GetCurrencyName(c, *event.GuildID())
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay(fmt.Sprintf("⚠️ **主催者%s不足**: 最大支払額（%d %s）の保証金が必要です。親の%s残高を確認してください。（現在: %d %s）", cName, maxLiability, cName, cName, points, cName)),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	// Fetch updated session
	var dbSession models.ChinchiroSession
	if err := c.GormDB().Preload("Players").Where("id = ?", sessionID).First(&dbSession).Error; err != nil {
		return errors.NewError(err)
	}

	msgUpdate := discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(ChinchiroMessage(c, &dbSession, event.Locale())...).
		BuildUpdate()

	_ = event.UpdateMessage(msgUpdate)
	return nil
}

func ChinchiroCancelHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID(), ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	sessionID, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}

	// Lock session, verify state, delete atomically, then refund joined kids
	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var session models.ChinchiroSession
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Preload("Players").
			Where("id = ?", sessionID).
			First(&session).Error; err != nil {
			return err
		}

		if session.HostUserID != event.User().ID {
			return errChinchiroNotHost
		}

		if session.State != models.ChinchiroStateLobby {
			return errChinchiroNotInLobby
		}

		players := session.Players

		res := tx.Where("id = ? AND state = ?", sessionID, models.ChinchiroStateLobby).
			Delete(&models.ChinchiroSession{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}

		for _, p := range players {
			if !p.IsHost {
				if err := currency.AddPointTx(tx, p.UserID, *event.GuildID(), session.Bet); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if txErr != nil {
		if errors.Is(txErr, gorm.ErrRecordNotFound) {
			return respondSessionNotFound(event)
		}
		if errors.Is(txErr, errChinchiroNotHost) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ 主催者のみがロビーをキャンセルできます。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errChinchiroNotInLobby) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ すでにゲームが開始されているためキャンセルできません。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	builder := discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay("🚫 **チンチロリンゲームは主催者によってキャンセルされました。**"),
			).WithAccentColor(0x7F8C8D),
		)

	_ = event.UpdateMessage(builder.BuildUpdate())
	return nil
}

func ChinchiroRollHandler(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	args := strings.Split(event.Data.CustomID(), ":")
	if len(args) < 3 {
		return errors.NewError(fmt.Errorf("invalid custom ID"))
	}
	sessionID, err := uuid.Parse(args[2])
	if err != nil {
		return errors.NewError(err)
	}

	var pendingMessages []string
	var sessionChannelID snowflake.ID
	var sessionFinished bool
	collectMessages := event.Client() != nil

	txErr := c.GormDB().Transaction(func(tx *gorm.DB) error {
		var session models.ChinchiroSession
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Preload("Players").
			Where("id = ?", sessionID).
			First(&session).Error; err != nil {
			return err
		}
		sessionChannelID = session.ChannelID

		// Sort players by CreatedAt to maintain stable display and rotation order
		sort.SliceStable(session.Players, func(i, j int) bool {
			return session.Players[i].CreatedAt.Before(session.Players[j].CreatedAt)
		})

		if session.State != models.ChinchiroStateHostRolling && session.State != models.ChinchiroStateKidsRolling {
			return errChinchiroNotRollable
		}

		switch session.State {
		case models.ChinchiroStateHostRolling:
			if event.User().ID != session.HostUserID {
				return errChinchiroNotHostTurn
			}

			origHostIndex := session.CurrentHostIndex
			origHostRollCount := session.HostRollCount

			// Host rolls
			dices := rollChinchiroDices()
			newHostRollCount := origHostRollCount + 1
			hostDicesStr := formatDices(dices)
			_, score, mult := evaluateHand(dices)

			if score != 0 || newHostRollCount >= 3 {
				if mult != 1 && mult != 0 {
					// Instant win or instant loss for host: claim state transition atomically before crediting points
					res := tx.Model(&models.ChinchiroSession{}).
						Where("id = ? AND state = ? AND current_host_index = ? AND host_roll_count = ?",
							session.ID, models.ChinchiroStateHostRolling, origHostIndex, origHostRollCount).
						Updates(map[string]any{
							"host_roll_count": newHostRollCount,
							"host_dices":      hostDicesStr,
							"host_point":      score,
							"state":           models.ChinchiroStateFinished,
						})
					if res.Error != nil {
						return res.Error
					}
					if res.RowsAffected != 1 {
						return errChinchiroNotRollable
					}

					session.HostRollCount = newHostRollCount
					session.HostDices = hostDicesStr
					session.HostPoint = score
					session.State = models.ChinchiroStateFinished

					if err := resolveChinchiroInstantResult(tx, &session, mult); err != nil {
						return err
					}
					msgs, fin, err := advanceToNextRoundOrFinishTx(c, tx, &session, collectMessages)
					if err != nil {
						return err
					}
					pendingMessages = msgs
					sessionFinished = fin
					return tx.Omit(clause.Associations).Save(&session).Error
				}

				// Normal point or Menashi (after 3 rolls): transition to Kids rolling
				res := tx.Model(&models.ChinchiroSession{}).
					Where("id = ? AND state = ? AND current_host_index = ? AND host_roll_count = ?",
						session.ID, models.ChinchiroStateHostRolling, origHostIndex, origHostRollCount).
					Updates(map[string]any{
						"host_roll_count":      newHostRollCount,
						"host_dices":           hostDicesStr,
						"host_point":           score,
						"state":                models.ChinchiroStateKidsRolling,
						"current_player_index": 0,
					})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected != 1 {
					return errChinchiroNotRollable
				}
				return nil
			}

			// Host rolled Menashi, has remaining roll count
			res := tx.Model(&models.ChinchiroSession{}).
				Where("id = ? AND state = ? AND current_host_index = ? AND host_roll_count = ?",
					session.ID, models.ChinchiroStateHostRolling, origHostIndex, origHostRollCount).
				Updates(map[string]any{
					"host_roll_count": newHostRollCount,
					"host_dices":      hostDicesStr,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return errChinchiroNotRollable
			}
			return nil

		case models.ChinchiroStateKidsRolling:
			kids := make([]*models.ChinchiroPlayer, 0, len(session.Players))
			for i := range session.Players {
				if !session.Players[i].IsHost {
					kids = append(kids, &session.Players[i])
				}
			}
			if session.CurrentPlayerIndex < 0 || session.CurrentPlayerIndex >= len(kids) {
				return fmt.Errorf("invalid current player index")
			}
			activeKid := kids[session.CurrentPlayerIndex]

			if event.User().ID != activeKid.UserID {
				return errChinchiroNotPlayerTurn
			}

			origHostIndex := session.CurrentHostIndex
			origPlayerIndex := session.CurrentPlayerIndex
			origRollCount := activeKid.RollCount

			// Active kid rolls
			dices := rollChinchiroDices()
			newRollCount := origRollCount + 1
			kidDicesStr := formatDices(dices)
			_, score, _ := evaluateHand(dices)

			if score != 0 || newRollCount >= 3 {
				if origPlayerIndex+1 >= len(kids) {
					// Last kid finished: claim settlement transition atomically before crediting points
					sessRes := tx.Model(&models.ChinchiroSession{}).
						Where("id = ? AND state = ? AND current_host_index = ? AND current_player_index = ?",
							session.ID, models.ChinchiroStateKidsRolling, origHostIndex, origPlayerIndex).
						Update("state", models.ChinchiroStateFinished)
					if sessRes.Error != nil {
						return sessRes.Error
					}
					if sessRes.RowsAffected != 1 {
						return errChinchiroNotRollable
					}
				} else {
					// Advance to next kid atomically
					sessRes := tx.Model(&models.ChinchiroSession{}).
						Where("id = ? AND state = ? AND current_host_index = ? AND current_player_index = ?",
							session.ID, models.ChinchiroStateKidsRolling, origHostIndex, origPlayerIndex).
						Update("current_player_index", origPlayerIndex+1)
					if sessRes.Error != nil {
						return sessRes.Error
					}
					if sessRes.RowsAffected != 1 {
						return errChinchiroNotRollable
					}
				}

				kidRes := tx.Model(&models.ChinchiroPlayer{}).
					Where("id = ? AND session_id = ? AND roll_count = ?", activeKid.ID, session.ID, origRollCount).
					Updates(map[string]any{
						"roll_count": newRollCount,
						"dices":      kidDicesStr,
						"point":      score,
					})
				if kidRes.Error != nil {
					return kidRes.Error
				}
				if kidRes.RowsAffected != 1 {
					return errChinchiroNotRollable
				}

				activeKid.RollCount = newRollCount
				activeKid.Dices = kidDicesStr
				activeKid.Point = score

				if origPlayerIndex+1 >= len(kids) {
					session.State = models.ChinchiroStateFinished
					if err := resolveChinchiroNormalResults(tx, &session); err != nil {
						return err
					}
					msgs, fin, err := advanceToNextRoundOrFinishTx(c, tx, &session, collectMessages)
					if err != nil {
						return err
					}
					pendingMessages = msgs
					sessionFinished = fin
					return tx.Omit(clause.Associations).Save(&session).Error
				}
				return nil
			}

			// Kid rolled Menashi, has remaining roll count
			kidRes := tx.Model(&models.ChinchiroPlayer{}).
				Where("id = ? AND session_id = ? AND roll_count = ?", activeKid.ID, session.ID, origRollCount).
				Updates(map[string]any{
					"roll_count": newRollCount,
					"dices":      kidDicesStr,
				})
			if kidRes.Error != nil {
				return kidRes.Error
			}
			if kidRes.RowsAffected != 1 {
				return errChinchiroNotRollable
			}

			var sessionMatchCount int64
			if err := tx.Model(&models.ChinchiroSession{}).
				Where("id = ? AND state = ? AND current_host_index = ? AND current_player_index = ?",
					session.ID, models.ChinchiroStateKidsRolling, origHostIndex, origPlayerIndex).
				Count(&sessionMatchCount).Error; err != nil {
				return err
			}
			if sessionMatchCount != 1 {
				return errChinchiroNotRollable
			}
			return nil
		}

		return errChinchiroNotRollable
	})
	if txErr != nil {
		if errors.Is(txErr, gorm.ErrRecordNotFound) {
			return respondSessionNotFound(event)
		}
		if errors.Is(txErr, errChinchiroNotRollable) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ ロールできる状態ではありません。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errChinchiroNotHostTurn) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ 親のロール番です。他プレイヤーはロールできません。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		if errors.Is(txErr, errChinchiroNotPlayerTurn) {
			builder := discordutil.NewMessageBuilder().
				SetIsComponentsV2(true).
				SetComponents(
					discord.NewContainer(
						discord.NewTextDisplay("⚠️ あなたのロール番ではありません。"),
					).WithAccentColor(0xE74C3C),
				).
				AddFlags(discord.MessageFlagEphemeral)
			_ = discordutil.RespondMessage(event, builder)
			return nil
		}
		return errors.NewError(txErr)
	}

	if sessionFinished {
		chinchiro_sessions.Delete(sessionID)
	}

	// Send round summary and host-skip messages after the transaction commits
	if event.Client() != nil {
		for _, msg := range pendingMessages {
			_, _ = event.Client().Rest.CreateMessage(sessionChannelID, discordutil.NewMessageBuilder().
				SetContent(msg).
				BuildCreate())
		}
	}

	// Fetch updated session
	var dbSession models.ChinchiroSession
	if err := c.GormDB().Preload("Players").Where("id = ?", sessionID).First(&dbSession).Error; err != nil {
		return errors.NewError(err)
	}

	msgUpdate := discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(ChinchiroMessage(c, &dbSession, event.Locale())...).
		BuildUpdate()

	_ = event.UpdateMessage(msgUpdate)
	return nil
}

func resolveChinchiroInstantResult(tx *gorm.DB, session *models.ChinchiroSession, mult int) error {
	numKids := int64(len(session.Players) - 1)
	maxLiability := session.Bet * 5 * numKids

	session.State = models.ChinchiroStateFinished

	if mult > 0 {
		// Host won instantly (Pinzoro, Zoro, Shigoro)
		// Host gets kids' bets
		hostRefund := maxLiability + (session.Bet * numKids)
		if err := currency.AddPointTx(tx, session.HostUserID, session.GuildID, hostRefund); err != nil {
			return err
		}
		// Kids get nothing
	} else if mult < 0 {
		// Host lost instantly (Hifumi)
		// Host pays 2x to each kid
		hostRefund := maxLiability - (session.Bet * 2 * numKids)
		if hostRefund > 0 {
			if err := currency.AddPointTx(tx, session.HostUserID, session.GuildID, hostRefund); err != nil {
				return err
			}
		}
		// Each kid gets: their bet back + 2x bet = 3x bet total
		for _, p := range session.Players {
			if !p.IsHost {
				if err := currency.AddPointTx(tx, p.UserID, session.GuildID, session.Bet*3); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func resolveChinchiroNormalResults(tx *gorm.DB, session *models.ChinchiroSession) error {
	numKids := int64(len(session.Players) - 1)
	maxLiability := session.Bet * 5 * numKids

	hostNetChange := int64(0)

	for _, p := range session.Players {
		if p.IsHost {
			continue
		}

		// Evaluate kids' point vs host's point
		// Ranks are based on the Point value
		// E.g., Pinzoro is 30, Zoro is 22-26, Shigoro is 10, Point is 1-6, Menashi is 0, Hifumi is -1
		if p.Point > session.HostPoint {
			// Kid wins
			mult := 1
			// Payout multiplier depends on kid's hand:
			// Pinzoro (30): 5x
			// Zoro (22-26): 3x
			// Shigoro (10): 2x
			// Normal point / Menashi: 1x
			if p.Point == 30 {
				mult = 5
			} else if p.Point > 20 {
				mult = 3
			} else if p.Point == 10 {
				mult = 2
			}

			// Kid receives their bet back + (bet * mult) from host = bet * (mult + 1)
			if err := currency.AddPointTx(tx, p.UserID, session.GuildID, session.Bet*int64(mult+1)); err != nil {
				return err
			}
			hostNetChange -= session.Bet * int64(mult)
		} else if p.Point < session.HostPoint {
			// Kid loses
			// If kid gets Hifumi (-1), kid pays 1x loss (just loses their initial bet)
			// Host collects the kid's bet (which is already deducted)
			hostNetChange += session.Bet
		} else {
			// Draw
			// Kid gets their bet back
			if err := currency.AddPointTx(tx, p.UserID, session.GuildID, session.Bet); err != nil {
				return err
			}
		}
	}

	hostRefund := maxLiability + hostNetChange
	if hostRefund > 0 {
		if err := currency.AddPointTx(tx, session.HostUserID, session.GuildID, hostRefund); err != nil {
			return err
		}
	}
	return nil
}

func respondSessionNotFound(event *events.ComponentInteractionCreate) errors.Error {
	builder := discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(
			discord.NewContainer(
				discord.NewTextDisplay("⚠️ 指定されたゲームセッションが見つかりません。すでに終了しているか、キャンセルされた可能性があります。"),
			).WithAccentColor(0xE74C3C),
		).
		AddFlags(discord.MessageFlagEphemeral)
	_ = discordutil.RespondMessage(event, builder)
	return nil
}

func getPointTx(tx *gorm.DB, userID snowflake.ID, guildID snowflake.ID) (int64, error) {
	var userPoint models.Currency
	err := tx.Where("user_id = ? AND guild_id = ?", userID, guildID).FirstOrInit(&userPoint).Error
	if err != nil {
		return 0, err
	}
	return userPoint.Points, nil
}

func buildRoundSummaryText(c *components.Components, session *models.ChinchiroSession) string {
	cName := currency.GetCurrencyName(c, session.GuildID)
	var sb strings.Builder
	roundNum := session.CurrentHostIndex + 1
	fmt.Fprintf(&sb, "📢 **第 %d 回戦の結果発表** 📢\n🪙 ベット額: `%d %s`\n\n", roundNum, session.Bet, cName)

	hostDices := parseDices(session.HostDices)
	hHand, _, hostMult := evaluateHand(hostDices)
	hostNet := int64(0)
	kidsNetSummary := make(map[snowflake.ID]int64)

	for _, p := range session.Players {
		if p.IsHost {
			continue
		}
		var kidNet int64
		if hostMult > 1 {
			kidNet = -session.Bet
		} else if hostMult < 0 {
			kidNet = session.Bet * 2
		} else {
			if p.Point > session.HostPoint {
				mult := 1
				if p.Point == 30 {
					mult = 5
				} else if p.Point > 20 {
					mult = 3
				} else if p.Point == 10 {
					mult = 2
				}
				kidNet = session.Bet * int64(mult)
			} else if p.Point < session.HostPoint {
				kidNet = -session.Bet
			} else {
				kidNet = 0
			}
		}
		kidsNetSummary[p.UserID] = kidNet
		hostNet -= kidNet
	}

	sign := "+"
	if hostNet < 0 {
		sign = ""
	}
	fmt.Fprintf(&sb, "👑 **親**: <@%s> -> %s [%s] (収支: **%s%d %s**)\n",
		session.HostUserID.String(), getDiceStr(hostDices), hHand, sign, hostNet, cName)

	for _, p := range session.Players {
		if p.IsHost {
			continue
		}
		kDices := parseDices(p.Dices)
		kHand, _, _ := evaluateHand(kDices)
		net := kidsNetSummary[p.UserID]
		sign = "+"
		if net < 0 {
			sign = ""
		}
		fmt.Fprintf(&sb, "子: <@%s> -> %s [%s] (収支: **%s%d %s**)\n",
			p.UserID.String(), getDiceStr(kDices), kHand, sign, net, cName)
	}

	return sb.String()
}

func advanceToNextRoundOrFinish(c *components.Components, tx *gorm.DB, session *models.ChinchiroSession, client *bot.Client) error {
	messages, finished, err := advanceToNextRoundOrFinishTx(c, tx, session, client != nil)
	if err != nil {
		return err
	}
	if finished {
		chinchiro_sessions.Delete(session.ID)
	}
	if client != nil {
		for _, msg := range messages {
			_, _ = client.Rest.CreateMessage(session.ChannelID, discordutil.NewMessageBuilder().
				SetContent(msg).
				BuildCreate())
		}
	}
	return nil
}

func advanceToNextRoundOrFinishTx(c *components.Components, tx *gorm.DB, session *models.ChinchiroSession, collectMessages bool) ([]string, bool, error) {
	var messages []string
	var cName string
	if collectMessages {
		cName = currency.GetCurrencyName(c, session.GuildID)
		messages = append(messages, buildRoundSummaryText(c, session))
	}

	numPlayers := len(session.Players)
	for {
		session.CurrentHostIndex++
		if session.CurrentHostIndex >= numPlayers {
			// All players have been Host once! The game is completely finished.
			session.State = models.ChinchiroStateFinished
			return messages, true, nil
		}

		nextHost := &session.Players[session.CurrentHostIndex]
		numKids := int64(len(session.Players) - 1)
		maxLiability := session.Bet * 5 * numKids

		// Check if this new Host has enough points
		points, err := getPointTx(tx, nextHost.UserID, session.GuildID)
		if err != nil {
			continue
		}

		if points < maxLiability {
			// Skip this host due to insufficient points, and record a message
			if collectMessages {
				skipMsg := fmt.Sprintf("⚠️ <@%s> は%s不足のため、親の番をスキップします。（必要: %d %s, 現在: %d %s）", nextHost.UserID.String(), cName, maxLiability, cName, points, cName)
				messages = append(messages, skipMsg)
			}
			continue
		}

		// Check if all non-host players can afford the next round's bet
		for i := range session.Players {
			p := &session.Players[i]
			if p.UserID == nextHost.UserID {
				continue
			}
			kidPoints, err := getPointTx(tx, p.UserID, session.GuildID)
			if err != nil {
				return nil, false, err
			}
			if kidPoints < session.Bet {
				if collectMessages {
					finishMsg := fmt.Sprintf("⚠️ <@%s> は%s不足のため、ゲームを終了します。（必要: %d %s, 現在: %d %s）", p.UserID.String(), cName, session.Bet, cName, kidPoints, cName)
					messages = append(messages, finishMsg)
				}
				session.State = models.ChinchiroStateFinished
				return messages, true, nil
			}
		}

		// Isolate next-round escrow deductions in a savepoint so concurrent balance changes
		// roll back only the next-round deductions without reverting the settled round.
		escrowErr := tx.Transaction(func(spTx *gorm.DB) error {
			// Deduct/lock max liability from the new Host
			if err := currency.DeductPointTx(spTx, nextHost.UserID, session.GuildID, maxLiability); err != nil {
				return err
			}

			// Escrow session.Bet from each kid player based on the new host's UserID
			for i := range session.Players {
				p := &session.Players[i]
				if p.UserID != nextHost.UserID {
					if err := currency.DeductPointTx(spTx, p.UserID, session.GuildID, session.Bet); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if escrowErr != nil {
			if errors.Is(escrowErr, currency.ErrInsufficientPoints) {
				if collectMessages {
					finishMsg := fmt.Sprintf("⚠️ %s不足のプレイヤーがいるため、ゲームを終了します。", cName)
					messages = append(messages, finishMsg)
				}
				session.State = models.ChinchiroStateFinished
				return messages, true, nil
			}
			return nil, false, escrowErr
		}

		// Found a valid Host! Start the new round
		session.HostUserID = nextHost.UserID
		session.HostDices = ""
		session.HostRollCount = 0
		session.HostPoint = 0
		session.CurrentPlayerIndex = 0
		session.State = models.ChinchiroStateHostRolling

		// Reset all players' roll state in database
		for i := range session.Players {
			p := &session.Players[i]
			p.Dices = ""
			p.RollCount = 0
			p.Point = 0
			p.IsHost = (p.UserID == nextHost.UserID)
			if err := tx.Save(p).Error; err != nil {
				return nil, false, err
			}
		}

		return messages, false, nil
	}
}
