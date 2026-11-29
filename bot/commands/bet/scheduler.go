package bet

import (
	stderrors "errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"

	currencyCmd "github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/bot/components"
)

// betSchedulerWorker checks expired entry/vote deadlines and retries failed panel syncs,
// processing each session in its own isolated transaction.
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
		syncPanelMessage(svc, client, view, cName, locale)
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
		syncPanelMessage(svc, client, view, cName, locale)
	}

	// 3. Retry any previously failed panel edits without re-running state transitions or refunds
	syncIDs, err := svc.FindSessionsNeedingPanelSync()
	if err != nil {
		return err
	}
	for _, sessionID := range syncIDs {
		view, err := svc.GetSessionView(sessionID)
		if err != nil {
			slog.Error("failed to load bet session for panel resync", "sessionID", sessionID, "error", err)
			continue
		}
		cName := currencyCmd.GetCurrencyName(c, view.Session.GuildID)
		locale := sessionLocale(view.Session.Locale)
		syncPanelMessage(svc, client, view, cName, locale)
	}

	return nil
}

// syncPanelMessage updates the Discord panel message and clears PanelNeedsSync on success
// (or on permanent 403/404 errors where retrying would never succeed).
func syncPanelMessage(svc *Service, client *bot.Client, view *SessionView, currencyName string, locale discord.Locale) {
	if view == nil || view.Session.MessageID == 0 {
		return
	}
	err := updatePanelMessage(client, view, currencyName, locale)
	if err == nil {
		if markErr := svc.MarkPanelSynced(view.Session.ID); markErr != nil {
			slog.Error("failed to clear panel_needs_sync", "sessionID", view.Session.ID, "error", markErr)
		}
		return
	}

	slog.Error("failed to update bet panel message", "sessionID", view.Session.ID, "error", err)
	if isPermanentDiscordError(err) {
		if markErr := svc.MarkPanelSynced(view.Session.ID); markErr != nil {
			slog.Error("failed to clear panel_needs_sync after permanent error", "sessionID", view.Session.ID, "error", markErr)
		}
	}
}

func isPermanentDiscordError(err error) bool {
	var restErr *rest.Error
	if stderrors.As(err, &restErr) && restErr.Response != nil {
		switch restErr.Response.StatusCode {
		case http.StatusForbidden, http.StatusNotFound:
			return true
		}
	}
	return false
}

func sessionLocale(raw string) discord.Locale {
	if raw == "" {
		return discord.LocaleJapanese
	}
	return discord.Locale(raw)
}
