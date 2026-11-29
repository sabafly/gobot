package bet

import (
	stderrors "errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	currencyCmd "github.com/sabafly/gobot/bot/commands/currency"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/errors"
	"github.com/sabafly/gobot/internal/i18n"
)

// --- Slash Command Handlers ---

func handleCreateCommand(_ *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	data := event.SlashCommandInteractionData()
	locale := event.Locale()

	mode := models.BetMode(data.String("mode"))
	title := data.String("title")
	allowVoteChange, _ := data.OptBool("allow_vote_change")

	switch mode {
	case models.BetModePoll:
		customID := fmt.Sprintf("bet:create_poll:%t", allowVoteChange)
		if err := event.Modal(discordutil.NewModalCreateBuilder().
			SetCustomID(customID).
			SetTitle(i18n.TranslateText(locale, "command.bet.modal.create_poll.title")).
			SetComponents(
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_poll.input.title.label"),
					discord.TextInputComponent{
						CustomID:    "title",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_poll.input.title.placeholder"),
						Required:    true,
						MinLength:   new(1),
						MaxLength:   models.MaxBetTitleLength,
						Value:       title,
					}),
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_poll.input.options.label"),
					discord.TextInputComponent{
						CustomID:    "options",
						Style:       discord.TextInputStyleParagraph,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_poll.input.options.placeholder"),
						Required:    true,
						MinLength:   new(3),
						MaxLength:   4000,
					}),
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_poll.input.prize_pool.label"),
					discord.TextInputComponent{
						CustomID:    "prize_pool",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_poll.input.prize_pool.placeholder"),
						Required:    false,
						MinLength:   new(1),
						MaxLength:   12,
					}),
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_poll.input.deadline.label"),
					discord.TextInputComponent{
						CustomID:    "vote_deadline",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_poll.input.deadline.placeholder"),
						Required:    false,
						MinLength:   new(1),
						MaxLength:   10,
					}),
			).
			Build()); err != nil {
			return errors.NewError(err)
		}
		return nil

	case models.BetModeRace:
		customID := fmt.Sprintf("bet:create_race:%t", allowVoteChange)
		if err := event.Modal(discordutil.NewModalCreateBuilder().
			SetCustomID(customID).
			SetTitle(i18n.TranslateText(locale, "command.bet.modal.create_race.title")).
			SetComponents(
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_race.input.title.label"),
					discord.TextInputComponent{
						CustomID:    "title",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_race.input.title.placeholder"),
						Required:    true,
						MinLength:   new(1),
						MaxLength:   models.MaxBetTitleLength,
						Value:       title,
					}),
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_race.input.entry_fee.label"),
					discord.TextInputComponent{
						CustomID:    "entry_fee",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_race.input.entry_fee.placeholder"),
						Required:    false,
						MinLength:   new(1),
						MaxLength:   12,
					}),
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_race.input.prize_pool.label"),
					discord.TextInputComponent{
						CustomID:    "prize_pool",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_race.input.prize_pool.placeholder"),
						Required:    false,
						MinLength:   new(1),
						MaxLength:   12,
					}),
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_race.input.entry_deadline.label"),
					discord.TextInputComponent{
						CustomID:    "entry_deadline",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_race.input.entry_deadline.placeholder"),
						Required:    false,
						MinLength:   new(1),
						MaxLength:   10,
					}),
				discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.create_race.input.vote_deadline.label"),
					discord.TextInputComponent{
						CustomID:    "vote_deadline",
						Style:       discord.TextInputStyleShort,
						Placeholder: i18n.TranslateText(locale, "command.bet.modal.create_race.input.vote_deadline.placeholder"),
						Required:    false,
						MinLength:   new(1),
						MaxLength:   10,
					}),
			).
			Build()); err != nil {
			return errors.NewError(err)
		}
		return nil

	default:
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.invalid_mode"))
	}
}

func handleListCommand(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	locale := event.Locale()
	svc := NewService(c.GormDB())

	sessions, err := svc.ListActiveSessions(*event.GuildID(), 25)
	if err != nil {
		return errors.NewError(err)
	}

	if len(sessions) == 0 {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.message.list_empty"))
	}

	var lines []string
	for _, s := range sessions {
		link := ""
		if s.MessageID != 0 {
			link = fmt.Sprintf(" — [Jump](https://discord.com/channels/%d/%d/%d)", s.GuildID, s.ChannelID, s.MessageID)
		}
		lines = append(lines, fmt.Sprintf("%s **%s** (%s / %s)%s",
			statusEmoji[s.Status],
			s.Title,
			modeDisplayText(s.Mode, locale),
			statusText(s.Status, locale),
			link,
		))
	}

	container := discord.NewContainer(
		discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.message.list_title")),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(strings.Join(lines, "\n")),
	).WithAccentColor(0x3498DB)

	if err := event.CreateMessage(discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(container).
		SetFlags(discord.MessageFlagEphemeral).
		BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func handleInfoCommand(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	locale := event.Locale()
	sessionID, err := uuid.Parse(strings.TrimSpace(event.SlashCommandInteractionData().String("session_id")))
	if err != nil {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
	}

	svc := NewService(c.GormDB())
	view, err := svc.GetSessionView(sessionID)
	if err != nil {
		if stderrors.Is(err, ErrSessionNotFound) {
			return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
		}
		return errors.NewError(err)
	}
	if view.Session.GuildID != *event.GuildID() {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
	}

	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())
	wager, err := svc.GetUserWager(sessionID, event.User().ID)
	if err != nil {
		return errors.NewError(err)
	}

	// Reuse panel header + body (without interactive buttons) plus user's wager info
	panelComponents := buildSessionLayout(view, cName, locale)
	infoComponents := make([]discord.LayoutComponent, 0, 3)
	for _, comp := range panelComponents {
		if _, isRow := comp.(discord.ActionRowComponent); !isRow {
			infoComponents = append(infoComponents, comp)
		}
	}

	var myInfo string
	if wager != nil {
		myInfo = i18n.TranslateText(locale, "command.bet.message.your_wager", map[string]any{
			"option":        wager.Option.Label,
			"amount":        wager.Amount,
			"currency_name": cName,
		})
	} else {
		myInfo = i18n.TranslateText(locale, "command.bet.message.no_wager")
	}
	if view.Session.MessageID != 0 {
		myInfo += fmt.Sprintf("\n[Jump](https://discord.com/channels/%d/%d/%d)",
			view.Session.GuildID, view.Session.ChannelID, view.Session.MessageID)
	}
	infoComponents = append(infoComponents, discord.NewContainer(
		discord.NewTextDisplay(myInfo),
	).WithAccentColor(0x5865F2))

	if err := event.CreateMessage(discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(infoComponents...).
		SetFlags(discord.MessageFlagEphemeral).
		BuildCreate()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func handleCancelCommand(c *components.Components, event *events.ApplicationCommandInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	locale := event.Locale()
	sessionID, err := uuid.Parse(strings.TrimSpace(event.SlashCommandInteractionData().String("session_id")))
	if err != nil {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
	}

	svc := NewService(c.GormDB())
	session, err := svc.GetSession(sessionID)
	if err != nil {
		if stderrors.Is(err, ErrSessionNotFound) {
			return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
		}
		return errors.NewError(err)
	}
	if session.GuildID != *event.GuildID() {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
	}
	if !canManageSession(c, event.Client(), *event.GuildID(), event.Member(), session) {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.only_organizer_or_admin"))
	}

	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	view, settlement, err := svc.CancelSession(sessionID)
	if err != nil {
		return respondDeferredDomainError(event, locale, currencyCmd.GetCurrencyName(c, *event.GuildID()), err)
	}

	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())
	if err := updatePanelMessage(event.Client(), view, cName, sessionLocale(view.Session.Locale)); err != nil {
		slog.Error("failed to update bet panel on /bet cancel", "sessionID", sessionID, "error", err)
	}
	go sendSettlementDMs(c.GormDB(), event.Client(), view.Session, settlement, cName)

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetContent(i18n.TranslateText(locale, "command.bet.message.cancelled", map[string]any{
			"currency_name": cName,
			"amount":        settlement.TotalCreditOut,
		})).
		SetFlags(discord.MessageFlagEphemeral)); err != nil {
		return errors.NewError(err)
	}
	return nil
}

// --- Autocomplete Handlers ---

func handleInfoAutocomplete(c *components.Components, event *events.AutocompleteInteractionCreate) errors.Error {
	return sessionAutocomplete(c, event, false)
}

func handleCancelAutocomplete(c *components.Components, event *events.AutocompleteInteractionCreate) errors.Error {
	return sessionAutocomplete(c, event, true)
}

func sessionAutocomplete(c *components.Components, event *events.AutocompleteInteractionCreate, activeOnly bool) errors.Error {
	if event.GuildID() == nil {
		return nil
	}
	svc := NewService(c.GormDB())
	var (
		sessions []models.BetSession
		err      error
	)
	if activeOnly {
		sessions, err = svc.ListActiveSessions(*event.GuildID(), 25)
	} else {
		sessions, err = svc.ListRecentSessions(*event.GuildID(), 25)
	}
	if err != nil {
		return errors.NewError(err)
	}

	query := strings.ToLower(strings.TrimSpace(event.Data.String("session_id")))
	choices := make([]discord.AutocompleteChoice, 0, len(sessions))
	for _, s := range sessions {
		if query != "" && !strings.Contains(strings.ToLower(s.Title), query) && !strings.Contains(strings.ToLower(s.ID.String()), query) {
			continue
		}
		name := truncateRunes(fmt.Sprintf("%s %s (%s)", statusEmoji[s.Status], s.Title, s.Mode), 100)
		choices = append(choices, discord.AutocompleteChoiceString{
			Name:  name,
			Value: s.ID.String(),
		})
		if len(choices) >= 25 {
			break
		}
	}
	if err := event.AutocompleteResult(choices); err != nil {
		return errors.NewError(err)
	}
	return nil
}

// --- Modal Handlers ---

func handleCreatePollModal(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()
	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())

	allowVoteChange, err := parseBoolCustomIDPart(event.Data.CustomID, 2)
	if err != nil {
		return errors.NewError(err)
	}

	prizePool, err := parseOptionalNonNegativeInt64(event.Data, "prize_pool")
	if err != nil {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_prize_pool"))
	}

	voteDeadline, err := parseOptionalDeadlineMinutes(event.Data, "vote_deadline")
	if err != nil {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_deadline"))
	}

	rawOptions := strings.Split(event.Data.Text("options"), "\n")
	svc := NewService(c.GormDB())
	view, err := svc.CreatePoll(CreatePollInput{
		GuildID:         *event.GuildID(),
		ChannelID:       event.Channel().ID(),
		OwnerID:         event.User().ID,
		Title:           event.Data.Text("title"),
		Options:         rawOptions,
		AllowVoteChange: allowVoteChange,
		PrizePool:       prizePool,
		VoteDeadline:    voteDeadline,
		Locale:          string(locale),
	})
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := postPanelOrCompensate(svc, event.Client(), view, cName, locale); err != nil {
		slog.Error("failed to post poll panel (compensated)", "sessionID", view.Session.ID, "error", err)
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.post_failed"))
	}

	return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.created"))
}

func handleCreateRaceModal(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()
	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())

	allowVoteChange, err := parseBoolCustomIDPart(event.Data.CustomID, 2)
	if err != nil {
		return errors.NewError(err)
	}

	entryFee, err := parseOptionalNonNegativeInt64(event.Data, "entry_fee")
	if err != nil {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_entry_fee"))
	}

	prizePool, err := parseOptionalNonNegativeInt64(event.Data, "prize_pool")
	if err != nil {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_prize_pool"))
	}

	entryDeadline, err := parseOptionalDeadlineMinutes(event.Data, "entry_deadline")
	if err != nil {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_entry_deadline"))
	}

	voteDeadline, err := parseOptionalDeadlineMinutes(event.Data, "vote_deadline")
	if err != nil {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_vote_deadline"))
	}

	svc := NewService(c.GormDB())
	view, err := svc.CreateRace(CreateRaceInput{
		GuildID:         *event.GuildID(),
		ChannelID:       event.Channel().ID(),
		OwnerID:         event.User().ID,
		Title:           event.Data.Text("title"),
		AllowVoteChange: allowVoteChange,
		EntryFee:        entryFee,
		PrizePool:       prizePool,
		EntryDeadline:   entryDeadline,
		VoteDeadline:    voteDeadline,
		Locale:          string(locale),
	})
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := postPanelOrCompensate(svc, event.Client(), view, cName, locale); err != nil {
		slog.Error("failed to post race panel (compensated)", "sessionID", view.Session.ID, "error", err)
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.post_failed"))
	}

	return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.race_created"))
}

func handleWagerModal(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()
	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())

	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID, 2)
	if err != nil {
		return errors.NewError(err)
	}

	selected := event.Data.StringValues("option")
	if len(selected) == 0 {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.option_not_found"))
	}
	optionID, err := uuid.Parse(selected[0])
	if err != nil {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.option_not_found"))
	}

	amount, err := strconv.ParseInt(strings.TrimSpace(event.Data.Text("amount")), 10, 64)
	if err != nil || amount <= 0 {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_amount", map[string]any{
			"currency_name": cName,
		}))
	}

	svc := NewService(c.GormDB())
	res, err := svc.PlaceWager(sessionID, event.User().ID, optionID, amount)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := updatePanelMessage(event.Client(), res.View, cName, sessionLocale(res.View.Session.Locale)); err != nil {
		slog.Error("failed to update bet panel after wager", "sessionID", sessionID, "error", err)
	}

	msgKey := "command.bet.message.voted"
	if res.Updated {
		msgKey = "command.bet.message.updated"
	}
	return respondDeferredText(event, i18n.TranslateText(locale, msgKey, map[string]any{
		"currency_name": cName,
		"amount":        res.Amount,
	}))
}

func handleDecideModal(c *components.Components, event *events.ModalSubmitInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}

	locale := event.Locale()
	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID, 2)
	if err != nil {
		return errors.NewError(err)
	}

	svc := NewService(c.GormDB())
	session, err := svc.GetSession(sessionID)
	if err != nil {
		if stderrors.Is(err, ErrSessionNotFound) {
			return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
		}
		return errors.NewError(err)
	}
	if !canManageSession(c, event.Client(), *event.GuildID(), event.Member(), session) {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.only_organizer_or_admin"))
	}
	if session.Status != models.BetStatusClosed {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.invalid_transition"))
	}

	winnerIDs, err := ParseWinnerIDs(event.Data.StringValues("winner"))
	if err != nil {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.no_winners_selected"))
	}

	if err := event.DeferCreateMessage(false); err != nil {
		return errors.NewError(err)
	}

	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())
	view, settlement, err := svc.SettleSession(sessionID, winnerIDs)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := updatePanelMessage(event.Client(), view, cName, sessionLocale(view.Session.Locale)); err != nil {
		slog.Error("failed to update bet panel after settlement", "sessionID", sessionID, "error", err)
	}
	go sendSettlementDMs(c.GormDB(), event.Client(), view.Session, settlement, cName)

	var resultMsg string
	if settlement.BurnedBetPool > 0 {
		resultMsg = i18n.TranslateText(locale, "command.bet.message.result_no_winners", map[string]any{
			"currency_name": cName,
			"winners":       strings.Join(settlement.WinnerLabels, ", "),
			"burned_pool":   settlement.BurnedBetPool,
			"entry_pool":    settlement.EntryFeePool,
			"prize_pool":    settlement.PrizePool,
		})
	} else if settlement.EntryFeePool > 0 || settlement.PrizePool > 0 {
		resultMsg = i18n.TranslateText(locale, "command.bet.message.result_with_pools", map[string]any{
			"currency_name": cName,
			"winners":       strings.Join(settlement.WinnerLabels, ", "),
			"total_pool":    settlement.TotalBetPool,
			"entry_pool":    settlement.EntryFeePool,
			"prize_pool":    settlement.PrizePool,
		})
	} else {
		resultMsg = i18n.TranslateText(locale, "command.bet.message.result", map[string]any{
			"currency_name": cName,
			"winners":       strings.Join(settlement.WinnerLabels, ", "),
			"total_pool":    settlement.TotalBetPool,
		})
	}

	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetContent(resultMsg)); err != nil {
		return errors.NewError(err)
	}
	return nil
}

// --- Component (Button) Handlers ---

func handleEntryButton(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()
	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())
	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID(), 2)
	if err != nil {
		return errors.NewError(err)
	}

	svc := NewService(c.GormDB())
	view, err := svc.EnterRace(sessionID, event.User().ID, event.User().EffectiveName())
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := updatePanelMessage(event.Client(), view, cName, sessionLocale(view.Session.Locale)); err != nil {
		slog.Error("failed to update bet panel after race entry", "sessionID", sessionID, "error", err)
	}

	if view.Session.EntryFee > 0 {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.entered_with_fee", map[string]any{
			"currency_name": cName,
			"fee":           view.Session.EntryFee,
		}))
	}
	return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.entered"))
}

func handleStartVoteButton(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()
	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())
	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID(), 2)
	if err != nil {
		return errors.NewError(err)
	}

	svc := NewService(c.GormDB())
	session, err := svc.GetSession(sessionID)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}
	if !canManageSession(c, event.Client(), *event.GuildID(), event.Member(), session) {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.only_organizer_or_admin"))
	}

	view, err := svc.StartVoting(sessionID)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := updatePanelMessage(event.Client(), view, cName, sessionLocale(view.Session.Locale)); err != nil {
		slog.Error("failed to update bet panel on start vote", "sessionID", sessionID, "error", err)
	}

	return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.vote_started"))
}

func handleWagerButton(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	locale := event.Locale()
	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID(), 2)
	if err != nil {
		return errors.NewError(err)
	}

	svc := NewService(c.GormDB())
	view, err := svc.GetSessionView(sessionID)
	if err != nil {
		if stderrors.Is(err, ErrSessionNotFound) {
			return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
		}
		return errors.NewError(err)
	}
	if view.Session.Status != models.BetStatusVoting {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.voting_closed"))
	}
	if len(view.Options) == 0 {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.option_not_found"))
	}

	cName := currencyCmd.GetCurrencyName(c, view.Session.GuildID)
	existing, err := svc.GetUserWager(sessionID, event.User().ID)
	if err != nil {
		return errors.NewError(err)
	}

	var statusLines []string
	defaultAmount := "100"
	if existing != nil {
		defaultAmount = strconv.FormatInt(existing.Amount, 10)
		statusLines = append(statusLines, i18n.TranslateText(locale, "command.bet.message.already_voted_status", map[string]any{
			"currency_name": cName,
			"option":        existing.Option.Label,
			"amount":        existing.Amount,
		}))
	}
	statusLines = append(statusLines, i18n.TranslateText(locale, "command.bet.message.current_stats", map[string]any{
		"currency_name": cName,
		"votes":         view.TotalWagers,
		"total_amount":  view.TotalBetPool,
	}))

	selectOptions := make([]discord.StringSelectMenuOption, 0, len(view.Options))
	for _, item := range view.Options {
		opt := discord.StringSelectMenuOption{
			Label: truncateRunes(item.Option.Label, 100),
			Value: item.Option.ID.String(),
		}
		if existing != nil && existing.OptionID == item.Option.ID {
			opt.Default = true
		}
		selectOptions = append(selectOptions, opt)
	}

	if err := event.Modal(discordutil.NewModalCreateBuilder().
		SetCustomID(fmt.Sprintf("bet:wager:%s", sessionID)).
		SetTitle(truncateRunes(i18n.TranslateText(locale, "command.bet.modal.vote.title"), 45)).
		SetComponents(
			discord.NewTextDisplay(strings.Join(statusLines, "\n")),
			discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.vote.input.option.label"),
				discord.StringSelectMenuComponent{
					CustomID:    "option",
					Placeholder: i18n.TranslateText(locale, "command.bet.modal.vote.input.option.placeholder"),
					Options:     selectOptions,
					MinValues:   new(1),
					MaxValues:   1,
				}),
			discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.vote.input.amount.label"),
				discord.TextInputComponent{
					CustomID:    "amount",
					Style:       discord.TextInputStyleShort,
					Placeholder: i18n.TranslateText(locale, "command.bet.modal.vote.input.amount.placeholder"),
					Required:    true,
					MinLength:   new(1),
					MaxLength:   12,
					Value:       defaultAmount,
				}),
		).
		Build()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func handleCloseVoteButton(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()
	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())
	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID(), 2)
	if err != nil {
		return errors.NewError(err)
	}

	svc := NewService(c.GormDB())
	session, err := svc.GetSession(sessionID)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}
	if !canManageSession(c, event.Client(), *event.GuildID(), event.Member(), session) {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.only_organizer_or_admin"))
	}

	view, err := svc.CloseVoting(sessionID)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := updatePanelMessage(event.Client(), view, cName, sessionLocale(view.Session.Locale)); err != nil {
		slog.Error("failed to update bet panel on close vote", "sessionID", sessionID, "error", err)
	}

	return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.closed"))
}

func handleDecideButton(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	locale := event.Locale()
	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID(), 2)
	if err != nil {
		return errors.NewError(err)
	}

	svc := NewService(c.GormDB())
	view, err := svc.GetSessionView(sessionID)
	if err != nil {
		if stderrors.Is(err, ErrSessionNotFound) {
			return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
		}
		return errors.NewError(err)
	}
	if !canManageSession(c, event.Client(), *event.GuildID(), event.Member(), &view.Session) {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.only_organizer_or_admin"))
	}
	if view.Session.Status != models.BetStatusClosed {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.invalid_transition"))
	}

	// Only real options (max 25) appear here; cancellation is handled by the dedicated Cancel button / /bet cancel.
	selectOptions := make([]discord.StringSelectMenuOption, 0, len(view.Options))
	for _, item := range view.Options {
		selectOptions = append(selectOptions, discord.StringSelectMenuOption{
			Label: truncateRunes(item.Option.Label, 100),
			Value: item.Option.ID.String(),
		})
	}
	if len(selectOptions) == 0 {
		return respondEphemeralError(event, i18n.TranslateText(locale, "command.bet.error.option_not_found"))
	}

	if err := event.Modal(discordutil.NewModalCreateBuilder().
		SetCustomID(fmt.Sprintf("bet:decide:%s", sessionID)).
		SetTitle(i18n.TranslateText(locale, "command.bet.modal.decide.title")).
		SetComponents(
			discord.NewLabel(i18n.TranslateText(locale, "command.bet.modal.decide.input.winner.label"),
				discord.StringSelectMenuComponent{
					CustomID:    "winner",
					Placeholder: i18n.TranslateText(locale, "command.bet.modal.decide.input.winner.placeholder"),
					Options:     selectOptions,
					MinValues:   new(1),
					MaxValues:   len(selectOptions),
				}),
		).
		Build()); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func handleCancelButton(c *components.Components, event *events.ComponentInteractionCreate) errors.Error {
	if event.GuildID() == nil {
		return errors.NewError(fmt.Errorf("this command can only be used in a guild"))
	}
	if err := event.DeferCreateMessage(true); err != nil {
		return errors.NewError(err)
	}

	locale := event.Locale()
	cName := currencyCmd.GetCurrencyName(c, *event.GuildID())
	sessionID, err := parseUUIDCustomIDPart(event.Data.CustomID(), 2)
	if err != nil {
		return errors.NewError(err)
	}

	svc := NewService(c.GormDB())
	session, err := svc.GetSession(sessionID)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}
	if !canManageSession(c, event.Client(), *event.GuildID(), event.Member(), session) {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.only_organizer_or_admin"))
	}

	view, settlement, err := svc.CancelSession(sessionID)
	if err != nil {
		return respondDeferredDomainError(event, locale, cName, err)
	}

	if err := updatePanelMessage(event.Client(), view, cName, sessionLocale(view.Session.Locale)); err != nil {
		slog.Error("failed to update bet panel on cancel button", "sessionID", sessionID, "error", err)
	}
	go sendSettlementDMs(c.GormDB(), event.Client(), view.Session, settlement, cName)

	return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.cancelled", map[string]any{
		"currency_name": cName,
		"amount":        settlement.TotalCreditOut,
	}))
}

// --- Shared Helpers ---

// canManageSession returns true if the user is the session organizer, has ManageGuild/Administrator,
// or holds the custom `bet.admin` permission.
func canManageSession(c *components.Components, client *bot.Client, guildID snowflake.ID, member *discord.ResolvedMember, session *models.BetSession) bool {
	if member == nil {
		return false
	}
	if session.IsOwner(member.User.ID) {
		return true
	}
	if member.Permissions.Has(discord.PermissionAdministrator) || member.Permissions.Has(discord.PermissionManageGuild) {
		return true
	}
	g, err := c.GuildCreateID(c.Ctx(), guildID)
	if err != nil {
		slog.Error("failed to load guild for bet admin permission check", "guildID", guildID, "error", err)
		return false
	}
	return generic.PermissionCheck(c.Ctx(), c, g, client, *member, guildID, []generic.Permission{
		generic.PermissionString("bet.admin"),
	})
}

// postPanelOrCompensate posts the session panel to Discord; if posting fails, it compensates by cancelling
// the session so any deducted prize pool is immediately refunded.
func postPanelOrCompensate(svc *Service, client *bot.Client, view *SessionView, currencyName string, locale discord.Locale) error {
	layout := buildSessionLayout(view, currencyName, locale)
	msg, err := client.Rest.CreateMessage(view.Session.ChannelID, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(layout...).
		BuildCreate())
	if err != nil {
		if _, _, cancelErr := svc.CancelSession(view.Session.ID); cancelErr != nil {
			slog.Error("failed to compensate bet session after panel post failure", "sessionID", view.Session.ID, "error", cancelErr)
		}
		return err
	}
	if err := svc.SetMessageID(view.Session.ID, msg.ID); err != nil {
		slog.Error("failed to save bet message ID", "sessionID", view.Session.ID, "messageID", msg.ID, "error", err)
	}
	return nil
}

func updatePanelMessage(client *bot.Client, view *SessionView, currencyName string, locale discord.Locale) error {
	if client == nil || client.Rest == nil || view.Session.MessageID == 0 {
		return nil
	}
	layout := buildSessionLayout(view, currencyName, locale)
	_, err := client.Rest.UpdateMessage(view.Session.ChannelID, view.Session.MessageID, discordutil.NewMessageBuilder().
		SetIsComponentsV2(true).
		SetComponents(layout...).
		BuildUpdate())
	return err
}

func parseBoolCustomIDPart(customID string, idx int) (bool, error) {
	parts := strings.Split(customID, ":")
	if len(parts) <= idx {
		return false, fmt.Errorf("invalid custom ID: %s", customID)
	}
	return strconv.ParseBool(parts[idx])
}

func parseUUIDCustomIDPart(customID string, idx int) (uuid.UUID, error) {
	parts := strings.Split(customID, ":")
	if len(parts) <= idx {
		return uuid.Nil, fmt.Errorf("invalid custom ID: %s", customID)
	}
	return uuid.Parse(parts[idx])
}

func parseOptionalNonNegativeInt64(data discord.ModalSubmitInteractionData, field string) (int64, error) {
	raw, ok := data.OptText(field)
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	val, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || val < 0 {
		return 0, ErrInvalidAmount
	}
	return val, nil
}

func parseOptionalDeadlineMinutes(data discord.ModalSubmitInteractionData, field string) (*time.Time, error) {
	raw, ok := data.OptText(field)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	mins, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || mins <= 0 {
		return nil, ErrInvalidDeadline
	}
	t := time.Now().Add(time.Duration(mins) * time.Minute)
	return &t, nil
}

func respondEphemeralError(event any, content string) errors.Error {
	if err := discordutil.RespondMessage(event, discordutil.NewMessageBuilder().
		SetContent(content).
		SetFlags(discord.MessageFlagEphemeral)); err != nil {
		return errors.NewError(err)
	}
	return nil
}

func respondDeferredText(event any, content string) errors.Error {
	return respondEphemeralError(event, content)
}

func respondDeferredDomainError(event any, locale discord.Locale, currencyName string, err error) errors.Error {
	var balErr *InsufficientBalanceError
	if stderrors.As(err, &balErr) {
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.insufficient_balance", map[string]any{
			"currency_name": currencyName,
			"required":      balErr.Required,
			"available":     balErr.Available,
		}))
	}

	switch {
	case stderrors.Is(err, ErrSessionNotFound):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.session_not_found"))
	case stderrors.Is(err, ErrOptionNotFound):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.option_not_found"))
	case stderrors.Is(err, ErrInvalidTitle):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_title"))
	case stderrors.Is(err, ErrInvalidOptionCount):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_option_count"))
	case stderrors.Is(err, ErrOptionTooLong):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.option_too_long"))
	case stderrors.Is(err, ErrDuplicateOption):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.duplicate_option"))
	case stderrors.Is(err, ErrDeadlineOrder):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_vote_deadline"))
	case stderrors.Is(err, ErrEntryClosed):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.entry_closed"))
	case stderrors.Is(err, ErrAlreadyEntered):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.already_entered"))
	case stderrors.Is(err, ErrMaxEntrantsReached):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.max_entrants"))
	case stderrors.Is(err, ErrMinEntrantsRequired):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.min_entrants"))
	case stderrors.Is(err, ErrVotingClosed):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.voting_closed"))
	case stderrors.Is(err, ErrNoChange):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.message.no_change"))
	case stderrors.Is(err, ErrCannotDecreaseWager):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.cannot_decrease"))
	case stderrors.Is(err, ErrCannotChangeOption):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.cannot_change_dest"))
	case stderrors.Is(err, ErrNoWinnersSelected), stderrors.Is(err, ErrInvalidWinner):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.no_winners_selected"))
	case stderrors.Is(err, ErrInvalidTransition), stderrors.Is(err, ErrSessionTerminal):
		return respondDeferredText(event, i18n.TranslateText(locale, "command.bet.error.invalid_transition"))
	default:
		return errors.NewError(err)
	}
}
