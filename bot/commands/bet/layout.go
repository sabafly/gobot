package bet

import (
	"fmt"
	"strings"

	"github.com/disgoorg/disgo/discord"

	"github.com/sabafly/gobot/database/models"
	"github.com/sabafly/gobot/internal/i18n"
)

var (
	statusEmoji = map[models.BetStatus]string{
		models.BetStatusEntry:     "📝",
		models.BetStatusVoting:    "🗳️",
		models.BetStatusClosed:    "🔒",
		models.BetStatusFinished:  "✅",
		models.BetStatusCancelled: "❌",
	}

	statusColor = map[models.BetStatus]int{
		models.BetStatusEntry:     0x3498DB, // Blue
		models.BetStatusVoting:    0xF1C40F, // Yellow
		models.BetStatusClosed:    0xE67E22, // Orange
		models.BetStatusFinished:  0x2ECC71, // Green
		models.BetStatusCancelled: 0xE74C3C, // Red
	}
)

func statusText(status models.BetStatus, locale discord.Locale) string {
	switch status {
	case models.BetStatusEntry:
		return i18n.TranslateText(locale, "command.bet.status.entry")
	case models.BetStatusVoting:
		return i18n.TranslateText(locale, "command.bet.status.voting")
	case models.BetStatusClosed:
		return i18n.TranslateText(locale, "command.bet.status.closed")
	case models.BetStatusFinished:
		return i18n.TranslateText(locale, "command.bet.status.finished")
	case models.BetStatusCancelled:
		return i18n.TranslateText(locale, "command.bet.status.cancelled")
	default:
		return string(status)
	}
}

func modeDisplayText(mode models.BetMode, locale discord.Locale) string {
	switch mode {
	case models.BetModePoll:
		return i18n.TranslateText(locale, "command.bet.mode.poll")
	case models.BetModeRace:
		return i18n.TranslateText(locale, "command.bet.mode.race")
	default:
		return string(mode)
	}
}

// buildSessionLayout builds the Discord Components V2 panel purely from a SessionView (no DB queries).
// Total component count stays constant (<= 10) even with 25 options, safely within Discord's 40-component limit.
func buildSessionLayout(view *SessionView, currencyName string, locale discord.Locale) []discord.LayoutComponent {
	s := view.Session

	// 1. Header Container
	header := discord.NewContainer().WithAccentColor(statusColor[s.Status])
	header = header.AddComponents(
		discord.NewTextDisplay(fmt.Sprintf("# %s", s.Title)),
		discord.NewTextDisplay(fmt.Sprintf(
			"%s %s %s\n%s <@%d> | %s %s",
			i18n.TranslateText(locale, "command.bet.layout.status_label"),
			statusEmoji[s.Status],
			statusText(s.Status, locale),
			i18n.TranslateText(locale, "command.bet.layout.organizer_label"),
			s.OwnerID,
			i18n.TranslateText(locale, "command.bet.layout.mode_label"),
			modeDisplayText(s.Mode, locale),
		)),
	)

	var metaLines []string
	if s.Mode == models.BetModeRace && s.EntryFee > 0 {
		metaLines = append(metaLines, fmt.Sprintf("%s %d %s",
			i18n.TranslateText(locale, "command.bet.layout.entry_fee_label"), s.EntryFee, currencyName))
	}
	if s.PrizePool > 0 {
		metaLines = append(metaLines, fmt.Sprintf("%s %d %s",
			i18n.TranslateText(locale, "command.bet.layout.prize_pool_label"), s.PrizePool, currencyName))
	}
	if s.AllowVoteChange {
		metaLines = append(metaLines, i18n.TranslateText(locale, "command.bet.layout.vote_change_allowed"))
	}
	if s.Mode == models.BetModeRace && s.EntryDeadline != nil && s.Status == models.BetStatusEntry {
		ts := s.EntryDeadline.Unix()
		metaLines = append(metaLines, fmt.Sprintf("%s %s (%s)",
			i18n.TranslateText(locale, "command.bet.layout.entry_deadline_label"),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleShortDateShortTime),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleRelative),
		))
	}
	if s.VoteDeadline != nil && (s.Status == models.BetStatusVoting || (s.Mode == models.BetModeRace && s.Status == models.BetStatusEntry)) {
		ts := s.VoteDeadline.Unix()
		metaLines = append(metaLines, fmt.Sprintf("%s %s (%s)",
			i18n.TranslateText(locale, "command.bet.layout.deadline_label"),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleShortDateShortTime),
			discord.FormattedTimestampMention(ts, discord.TimestampStyleRelative),
		))
	}
	if len(metaLines) > 0 {
		header = header.AddComponents(
			discord.NewSmallSeparator(),
			discord.NewTextDisplay(strings.Join(metaLines, "\n")),
		)
	}

	// 2. Options / Entrants Container
	body := discord.NewContainer().WithAccentColor(0x95A5A6)
	if s.Mode == models.BetModeRace && s.Status == models.BetStatusEntry {
		body = body.AddComponents(
			discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.layout.entrants_title")),
			discord.NewSmallSeparator(),
		)
		if len(view.Options) == 0 {
			body = body.AddComponents(
				discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.layout.no_entrants")),
			)
		} else {
			var lines []string
			for i, item := range view.Options {
				lines = append(lines, fmt.Sprintf("%d. %s", i+1, formatOptionDisplay(s.Mode, item.Option)))
			}
			body = body.AddComponents(discord.NewTextDisplay(strings.Join(lines, "\n")))
			summaryLines := []string{
				fmt.Sprintf("%s %d / %d",
					i18n.TranslateText(locale, "command.bet.layout.total_entrants_label"),
					view.EntrantCount, models.MaxBetOptions),
			}
			if view.EntryFeePool > 0 {
				summaryLines = append(summaryLines, fmt.Sprintf("%s %d %s",
					i18n.TranslateText(locale, "command.bet.layout.entry_pool_label"),
					view.EntryFeePool, currencyName))
			}
			body = body.AddComponents(
				discord.NewSmallSeparator(),
				discord.NewTextDisplay(strings.Join(summaryLines, "\n")),
			)
		}
	} else {
		body = body.AddComponents(
			discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.layout.options_title")),
			discord.NewSmallSeparator(),
		)
		if len(view.Options) == 0 {
			body = body.AddComponents(
				discord.NewTextDisplay(i18n.TranslateText(locale, "command.bet.layout.no_options")),
			)
		} else {
			var lines []string
			for i, item := range view.Options {
				marker := fmt.Sprintf("%d.", i+1)
				if item.Option.IsWinner {
					marker = "🏆"
				}
				display := formatOptionDisplay(s.Mode, item.Option)
				stat := i18n.TranslateText(locale, "command.bet.layout.option_votes", map[string]any{
					"currency_name": currencyName,
					"votes":         item.WagerCount,
					"points":        item.TotalAmount,
				})
				lines = append(lines, fmt.Sprintf("%s %s — %s", marker, display, stat))
			}
			body = body.AddComponents(discord.NewTextDisplay(strings.Join(lines, "\n")))

			summaryLines := []string{
				i18n.TranslateText(locale, "command.bet.layout.total_label") + " " +
					i18n.TranslateText(locale, "command.bet.layout.votes_points", map[string]any{
						"currency_name": currencyName,
						"votes":         view.TotalWagers,
						"points":        view.TotalBetPool,
					}),
			}
			if view.EntryFeePool > 0 {
				summaryLines = append(summaryLines, fmt.Sprintf("%s %d %s",
					i18n.TranslateText(locale, "command.bet.layout.entry_pool_label"),
					view.EntryFeePool, currencyName))
			}
			body = body.AddComponents(
				discord.NewSmallSeparator(),
				discord.NewTextDisplay(strings.Join(summaryLines, "\n")),
			)
		}
	}

	components := []discord.LayoutComponent{header, body}

	// 3. Action Buttons (independent Cancel button avoids SelectMenu 25-option overflow)
	actionRow := discord.NewActionRow()
	switch s.Status {
	case models.BetStatusEntry:
		actionRow = actionRow.AddComponents(
			discord.NewPrimaryButton(
				i18n.TranslateText(locale, "command.bet.button.entry"),
				fmt.Sprintf("bet:entry_btn:%s", s.ID),
			),
			discord.NewSuccessButton(
				i18n.TranslateText(locale, "command.bet.button.start_vote"),
				fmt.Sprintf("bet:start_vote_btn:%s", s.ID),
			),
			discord.NewDangerButton(
				i18n.TranslateText(locale, "command.bet.button.cancel"),
				fmt.Sprintf("bet:cancel_btn:%s", s.ID),
			),
		)
	case models.BetStatusVoting:
		actionRow = actionRow.AddComponents(
			discord.NewPrimaryButton(
				i18n.TranslateText(locale, "command.bet.button.vote"),
				fmt.Sprintf("bet:wager_btn:%s", s.ID),
			),
			discord.NewSecondaryButton(
				i18n.TranslateText(locale, "command.bet.button.close_vote"),
				fmt.Sprintf("bet:close_vote_btn:%s", s.ID),
			),
			discord.NewDangerButton(
				i18n.TranslateText(locale, "command.bet.button.cancel"),
				fmt.Sprintf("bet:cancel_btn:%s", s.ID),
			),
		)
	case models.BetStatusClosed:
		actionRow = actionRow.AddComponents(
			discord.NewSuccessButton(
				i18n.TranslateText(locale, "command.bet.button.decide_result"),
				fmt.Sprintf("bet:decide_btn:%s", s.ID),
			),
			discord.NewDangerButton(
				i18n.TranslateText(locale, "command.bet.button.cancel"),
				fmt.Sprintf("bet:cancel_btn:%s", s.ID),
			),
		)
	}
	if len(actionRow.Components) > 0 {
		components = append(components, actionRow)
	}

	return components
}

func formatOptionDisplay(mode models.BetMode, opt models.BetSessionOption) string {
	if mode == models.BetModeRace && opt.EntrantUserID != nil {
		return fmt.Sprintf("<@%d>", *opt.EntrantUserID)
	}
	return opt.Label
}
