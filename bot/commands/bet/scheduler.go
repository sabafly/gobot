package bet

import (
	"log/slog"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"

	currencyCmd "github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/bot/components"
)

// betSchedulerWorker checks expired entry/vote deadlines and processes each session in its own isolated transaction.
// Discord REST message updates and DM notifications are executed strictly outside DB transactions.
func betSchedulerWorker(c *components.Components, client *bot.Client) error {
	svc := NewService(c.GormDB())
	now := time.Now()

	// 1. Process expired race entry deadlines (entry -> voting or cancelled)
	entryIDs, err := svc.FindExpiredEntrySessionIDs(now)
	if err != nil {
		return err
	}
	for _, sessionID := range entryIDs {
		view, settlement, transitioned, err := svc.ProcessExpiredEntry(sessionID, now)
		if err != nil {
			slog.Error("failed to process expired bet entry deadline", "sessionID", sessionID, "error", err)
			continue
		}
		if !transitioned || view == nil {
			continue
		}

		cName := currencyCmd.GetCurrencyName(c, view.Session.GuildID)
		locale := sessionLocale(view.Session.Locale)
		if err := updatePanelMessage(client, view, cName, locale); err != nil {
			slog.Error("failed to update bet panel after entry deadline", "sessionID", sessionID, "error", err)
		}
		if settlement != nil {
			go sendSettlementDMs(c.GormDB(), client, view.Session, settlement, cName)
		}
	}

	// 2. Process expired voting deadlines (voting -> closed)
	voteIDs, err := svc.FindExpiredVotingSessionIDs(now)
	if err != nil {
		return err
	}
	for _, sessionID := range voteIDs {
		view, transitioned, err := svc.ProcessExpiredVoting(sessionID, now)
		if err != nil {
			slog.Error("failed to process expired bet vote deadline", "sessionID", sessionID, "error", err)
			continue
		}
		if !transitioned || view == nil {
			continue
		}

		cName := currencyCmd.GetCurrencyName(c, view.Session.GuildID)
		locale := sessionLocale(view.Session.Locale)
		if err := updatePanelMessage(client, view, cName, locale); err != nil {
			slog.Error("failed to update bet panel after vote deadline", "sessionID", sessionID, "error", err)
		}
	}

	return nil
}

func sessionLocale(raw string) discord.Locale {
	if raw == "" {
		return discord.LocaleJapanese
	}
	return discord.Locale(raw)
}
