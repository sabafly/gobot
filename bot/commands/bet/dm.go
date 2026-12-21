package bet

import (
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/i18n"
)

const settlementDMConcurrency = 5

type settlementDMDelivery struct {
	userID  snowflake.ID
	message discord.MessageCreate
}

// sendSettlementDMs asynchronously sends settlement or cancellation result DMs to all involved users.
// Runs outside any DB transaction; DB lookup errors abort DM sending to protect opt-out privacy.
func sendSettlementDMs(
	db *gorm.DB,
	client *bot.Client,
	session models.BetSession,
	res *SettlementResult,
	currencyName string,
) {
	if client == nil || client.Rest == nil || res == nil || len(res.OrderedUserIDs) == 0 {
		return
	}

	locale := sessionLocale(session.Locale)
	titleDisplay := i18n.TranslateText(locale, "command.bet.dm.title")
	bodyBudget := max(discordMaxTextDisplayTotal-utf8.RuneCountInString(titleDisplay)-50, 500)

	var resultText string
	if res.Cancelled {
		resultText = i18n.TranslateText(locale, "command.bet.status.cancelled")
	} else {
		resultText = formatWinnerSummary(res.WinnerLabels, 1000, locale)
	}

	accentColor := statusColor[models.BetStatusFinished]
	if res.Cancelled {
		accentColor = statusColor[models.BetStatusCancelled]
	}

	deliveries := make([]settlementDMDelivery, 0, len(res.OrderedUserIDs))
	recipientIDs := make([]snowflake.ID, 0, len(res.OrderedUserIDs))

	for _, uid := range res.OrderedUserIDs {
		info := res.UserSummaries[uid]
		if info == nil {
			continue
		}

		var lines []string
		if info.WagerAmount > 0 {
			switch {
			case res.Cancelled:
				lines = append(lines, i18n.TranslateText(locale, "command.bet.dm.body.cancel", map[string]any{
					"option":        info.WagerOptionLabel,
					"amount":        info.WagerAmount,
					"currency_name": currencyName,
				}))
			case info.IsWagerWinner:
				lines = append(lines, i18n.TranslateText(locale, "command.bet.dm.body.win", map[string]any{
					"option":        info.WagerOptionLabel,
					"amount":        info.WagerAmount,
					"winnings":      info.WagerPayout,
					"currency_name": currencyName,
				}))
			default:
				lines = append(lines, i18n.TranslateText(locale, "command.bet.dm.body.lose", map[string]any{
					"option":        info.WagerOptionLabel,
					"amount":        info.WagerAmount,
					"currency_name": currencyName,
				}))
			}
		}

		if session.Mode == models.BetModeRace && info.IsEntrant {
			switch {
			case res.Cancelled:
				if info.EntryPayout > 0 {
					lines = append(lines, i18n.TranslateText(locale, "command.bet.dm.body.entrant.cancel", map[string]any{
						"amount":        info.EntryPayout,
						"currency_name": currencyName,
					}))
				}
			case info.IsEntryWinner:
				lines = append(lines, i18n.TranslateText(locale, "command.bet.dm.body.entrant.win", map[string]any{
					"winnings":      info.EntryPayout,
					"currency_name": currencyName,
				}))
			default:
				lines = append(lines, i18n.TranslateText(locale, "command.bet.dm.body.entrant.lose", map[string]any{
					"currency_name": currencyName,
				}))
			}
		}

		if info.RefundedPrizePool > 0 {
			key := "command.bet.dm.body.organizer.cancel"
			if !res.Cancelled {
				key = "command.bet.dm.body.organizer.no_winner_refund"
			}
			lines = append(lines, i18n.TranslateText(locale, key, map[string]any{
				"amount":        info.RefundedPrizePool,
				"currency_name": currencyName,
			}))
		}

		if len(lines) == 0 {
			continue
		}

		bodyText := i18n.TranslateText(locale, "command.bet.dm.body", map[string]any{
			"title":   session.Title,
			"result":  resultText,
			"details": strings.Join(lines, "\n"),
		})
		bodyText = truncateRunes(bodyText, bodyBudget)

		msg := discordutil.NewMessageBuilder().
			SetIsComponentsV2(true).
			SetComponents(
				discord.NewContainer(
					discord.NewTextDisplay(titleDisplay),
					discord.NewTextDisplay(bodyText),
				).WithAccentColor(accentColor),
			).
			SetAllowedMentions(&discord.AllowedMentions{}).
			BuildCreate()

		deliveries = append(deliveries, settlementDMDelivery{
			userID:  uid,
			message: msg,
		})
		recipientIDs = append(recipientIDs, uid)
	}

	if len(deliveries) == 0 {
		return
	}
	if db == nil {
		slog.Error("database is nil; skipping bet settlement DMs", "sessionID", session.ID)
		return
	}

	sess := &gorm.Session{NewDB: true}
	if db.Statement != nil {
		sess.Context = db.Statement.Context
	}
	db = db.Session(sess)

	var users []models.User
	if err := db.Where("id IN ?", recipientIDs).Find(&users).Error; err != nil {
		slog.Error("failed to query user DM preferences; skipping bet settlement DMs", "sessionID", session.ID, "error", err)
		return
	}

	usersByID := make(map[snowflake.ID]models.User, len(users))
	for _, u := range users {
		usersByID[u.ID] = u
	}

	var g errgroup.Group
	g.SetLimit(settlementDMConcurrency)
	for _, delivery := range deliveries {
		user, ok := usersByID[delivery.userID]
		if !ok {
			user = models.User{
				ID:        delivery.userID,
				DMEnabled: true,
			}
		}
		if !user.DMEnabled {
			slog.Info("DM skipped for user as DM is disabled", "userID", user.ID)
			continue
		}

		u := user
		msg := delivery.message
		g.Go(func() error {
			if _, err := u.SendDM(client, msg); err != nil {
				slog.Error("failed to send bet settlement DM", "userID", u.ID, "sessionID", session.ID, "error", err)
			}
			return nil
		})
	}
	_ = g.Wait()
}
