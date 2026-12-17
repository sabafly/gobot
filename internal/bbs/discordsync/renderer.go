/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package discordsync

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/i18n"
)

const (
	ColorLocalBoard  = 0x2F5496
	ColorGlobalBoard = 0x3B7A57
	ColorNotice      = 0x4A5568
	ColorError       = 0xB83227

	ConsentCheckboxGroupCustomID = "consent_checks"
	ConsentOptTerms              = "terms"
	ConsentOptGuidelines         = "guidelines"
	ConsentOptPrivacy            = "privacy"

	PostMenuButtonLabel = "☰"
)

// FormatTimestamp5ch formats time in classic 5ch JST style using localized weekday labels.
func FormatTimestamp5ch(t time.Time, locale discord.Locale) string {
	jst := t.In(bbs.JSTLocation)
	var wdKey string
	switch jst.Weekday() {
	case time.Sunday:
		wdKey = "components.bbs.post.weekday.0"
	case time.Monday:
		wdKey = "components.bbs.post.weekday.1"
	case time.Tuesday:
		wdKey = "components.bbs.post.weekday.2"
	case time.Wednesday:
		wdKey = "components.bbs.post.weekday.3"
	case time.Thursday:
		wdKey = "components.bbs.post.weekday.4"
	case time.Friday:
		wdKey = "components.bbs.post.weekday.5"
	case time.Saturday:
		wdKey = "components.bbs.post.weekday.6"
	default:
		wdKey = "components.bbs.post.weekday.0"
	}
	wd := i18n.TranslateText(locale, wdKey)
	return fmt.Sprintf("%s(%s) %s.%03d",
		jst.Format("2006/01/02"),
		wd,
		jst.Format("15:04:05"),
		jst.Nanosecond()/1e6,
	)
}

func resolveAnonymousDisplayName(raw string, locale discord.Locale) string {
	sanitized := bbs.SanitizeDisplayName(raw)
	clean := bbs.ClearFormat(sanitized)
	if clean == "" || sanitized == bbs.DefaultAnonymousName {
		return i18n.TranslateText(locale, "components.bbs.post.default_name")
	}
	return clean
}

// RenderNotice builds a pure text-based Components V2 notice container (no emojis).
func RenderNotice(locale discord.Locale, title string, body string, color int) discord.MessageCreate {
	if color == 0 {
		color = ColorNotice
	}
	titleText := TruncateRunes(strings.TrimSpace(title), 200)
	if titleText == "" {
		titleText = i18n.TranslateText(locale, "components.bbs.common.notice_title")
	}
	bodyText := TruncateRunes(strings.TrimSpace(body), 3400)
	var comps []discord.ContainerSubComponent
	comps = append(comps, discord.NewTextDisplayf("### ■ %s", titleText))
	if bodyText != "" {
		comps = append(comps, discord.NewSmallSeparator(), discord.NewTextDisplay(bodyText))
	}
	return discord.NewMessageCreateV2(discord.NewContainer(comps...).WithAccentColor(color)).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderError builds a pure text-based Components V2 ephemeral error message (no emojis).
func RenderError(locale discord.Locale, title string, body string) discord.MessageCreate {
	mc := RenderNotice(locale, title, body, ColorError)
	return mc.WithEphemeral(true)
}

// BoardGuideOptions customizes board guide badges and read-only states for federated remotes.
type BoardGuideOptions struct {
	ProviderLabel string
	ReadOnly      bool
}

// RenderBoardGuide creates the pinned board panel / guide post in a board channel.
func RenderBoardGuide(board bbs.Board, mountID uuid.UUID, locale discord.Locale) discord.MessageCreate {
	return RenderBoardGuideWithOptions(board, mountID, BoardGuideOptions{}, locale)
}

// RenderBoardGuideWithOptions creates the pinned board panel / guide post with optional federation badge and read-only state.
func RenderBoardGuideWithOptions(board bbs.Board, mountID uuid.UUID, opts BoardGuideOptions, locale discord.Locale) discord.MessageCreate {
	scopeKey := "components.bbs.board_guide.scope.local"
	color := ColorLocalBoard
	if board.Scope == bbs.ScopeGlobal {
		scopeKey = "components.bbs.board_guide.scope.global"
		color = ColorGlobalBoard
	}
	scopeBadge := i18n.TranslateText(locale, scopeKey)
	if lbl := strings.TrimSpace(bbs.ClearFormat(opts.ProviderLabel)); lbl != "" {
		scopeBadge = fmt.Sprintf("%s [%s]", scopeBadge, lbl)
	}

	idKey := "components.bbs.board_guide.id.shown"
	if board.Rules.HideID {
		idKey = "components.bbs.board_guide.id.hidden"
	}
	idMode := i18n.TranslateText(locale, idKey)

	slipKey := "components.bbs.board_guide.slip.off"
	switch board.Rules.SLIP {
	case bbs.SLIPVVV:
		slipKey = "components.bbs.board_guide.slip.vvv"
	case bbs.SLIPVVVVV:
		slipKey = "components.bbs.board_guide.slip.vvvvv"
	}
	slipMode := i18n.TranslateText(locale, slipKey)

	desc := strings.TrimSpace(board.Description)
	if desc == "" {
		desc = i18n.TranslateText(locale, "components.bbs.board_guide.default_desc")
	} else {
		desc = bbs.ClearFormat(desc)
	}

	rules := board.Rules.Normalize()
	defName := resolveAnonymousDisplayName(rules.DefaultName, locale)
	createBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.board_guide.btn.new_thread"), MaxButtonLabelRunes)
	listBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.board_guide.btn.list"), MaxButtonLabelRunes)
	policyBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.board_guide.btn.policy"), MaxButtonLabelRunes)
	ruleLine := i18n.TranslateText(locale, "components.bbs.board_guide.rules", map[string]any{
		"default_name": defName,
		"id_mode":      idMode,
		"slip_mode":    slipMode,
		"max_res":      rules.MaxRes,
	})

	newThreadBtn := discord.NewPrimaryButton(createBtnLabel, fmt.Sprintf("/bbs/thread/new/%s", mountID))
	newThreadBtn.Disabled = opts.ReadOnly

	subComps := []discord.ContainerSubComponent{
		discord.NewTextDisplayf("## %s %s", scopeBadge, bbs.ClearFormat(board.Name)),
		discord.NewTextDisplay(TruncateRunes(desc, 1500)),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(ruleLine),
	}
	if opts.ReadOnly {
		subComps = append(subComps, discord.NewTextDisplay(i18n.TranslateText(locale, "components.bbs.board_guide.read_only_note")))
	}
	subComps = append(subComps,
		discord.NewLargeSeparator(),
		discord.NewActionRow(
			newThreadBtn,
			discord.NewSecondaryButton(listBtnLabel, fmt.Sprintf("/bbs/board/threads/%s", mountID)),
			discord.NewSecondaryButton(policyBtnLabel, "/bbs/consent/view/terms"),
		),
		discord.NewTextDisplayf("-# board:%s mount:%s", board.ID, mountID),
	)

	container := discord.NewContainer(subComps...).WithAccentColor(color)

	return discord.NewMessageCreateV2(container).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderPostHeader formats the 5ch-style header line for a single post.
func RenderPostHeader(post bbs.Post, threadRules bbs.BoardRules, locale discord.Locale) string {
	if post.Abone {
		return i18n.TranslateText(locale, "components.bbs.post.abone_header", map[string]any{
			"res": post.ResNumber,
		})
	}
	var namePart strings.Builder
	capName := bbs.ClearFormat(bbs.SanitizeDisplayName(post.Cap))
	if capName != "" {
		cleanUserName := bbs.ClearFormat(bbs.SanitizeDisplayName(post.Name))
		if cleanUserName == "" {
			namePart.WriteString("**")
			namePart.WriteString(capName)
			namePart.WriteString(" ★**")
			if post.Trip != "" {
				namePart.WriteString(" **")
				namePart.WriteString(bbs.ClearFormat(post.Trip))
				namePart.WriteString("**")
			}
		} else {
			namePart.WriteString(cleanUserName)
			if post.Trip != "" {
				namePart.WriteString(" **")
				namePart.WriteString(bbs.ClearFormat(post.Trip))
				namePart.WriteString("**")
			}
			namePart.WriteString(" **★")
			namePart.WriteString(capName)
			namePart.WriteString("**")
		}
	} else {
		name := resolveAnonymousDisplayName(post.Name, locale)
		if strings.TrimSpace(post.Name) == "" {
			name = resolveAnonymousDisplayName(threadRules.Normalize().DefaultName, locale)
		}
		namePart.WriteString(name)
		if post.Trip != "" {
			namePart.WriteString(" **")
			namePart.WriteString(bbs.ClearFormat(post.Trip))
			namePart.WriteString("**")
		}
	}
	if post.SlipText != "" {
		namePart.WriteString(" (")
		namePart.WriteString(bbs.ClearFormat(post.SlipText))
		namePart.WriteByte(')')
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d :%s:%s", post.ResNumber, namePart.String(), FormatTimestamp5ch(post.CreatedAt, locale))
	if post.AnonID != "" {
		fmt.Fprintf(&b, " ID:%s", post.AnonID)
	}
	return b.String()
}

func buildPostSection(postID uuid.UUID, header, body string) discord.SectionComponent {
	if strings.TrimSpace(header) == "" {
		header = "-"
	}
	if strings.TrimSpace(body) == "" {
		body = "-"
	}
	return discord.NewSection(
		discord.NewTextDisplay(header),
		discord.NewTextDisplay(body),
	).WithAccessory(
		discord.NewSecondaryButton(PostMenuButtonLabel, fmt.Sprintf("/bbs/post/menu/%s", postID)),
	)
}

// RenderPostComponents constructs the Components V2 layout for a single post message without silent truncation.
func RenderPostComponents(
	post bbs.Post,
	thread bbs.Thread,
	resolveURL func(resNum uint32) (string, bool),
	includeExtDat bool,
	locale discord.Locale,
) []discord.LayoutComponent {
	header := RenderPostHeader(post, thread.Rules, locale)
	if post.Abone {
		return []discord.LayoutComponent{
			buildPostSection(post.ID, header, i18n.TranslateText(locale, "components.bbs.post.abone_body")),
			discord.NewLargeSeparator(),
		}
	}

	var extDat string
	if includeExtDat && post.ResNumber == 1 && thread.ExtDat != "" {
		extDat = thread.ExtDat
	}

	maxRes := thread.Rules.Normalize().MaxRes
	formattedBody := bbs.RenderFormattedBody(post.Body, maxRes, resolveURL)

	comps := []discord.LayoutComponent{
		buildPostSection(post.ID, header, formattedBody),
	}

	mediaURLs := bbs.ExtractMediaURLs(post.Body)
	if len(mediaURLs) > 0 {
		items := make([]discord.MediaGalleryItem, 0, len(mediaURLs))
		for _, u := range mediaURLs {
			items = append(items, discord.MediaGalleryItem{
				Media: discord.UnfurledMediaItem{URL: u},
			})
		}
		comps = append(comps, discord.NewMediaGallery(items...))
	}

	comps = append(comps, discord.NewLargeSeparator())
	if extDat != "" {
		comps = append(comps, discord.NewTextDisplay(extDat))
	}
	return comps
}

// RenderPostMessageCreate wraps post components in a validated MessageCreate.
func RenderPostMessageCreate(
	post bbs.Post,
	thread bbs.Thread,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) discord.MessageCreate {
	comps := RenderPostComponents(post, thread, resolveURL, post.ResNumber == 1, locale)
	return discord.NewMessageCreateV2(comps...).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderPostMessageUpdate builds a MessageUpdate for anchor back-patching or abone updates.
func RenderPostMessageUpdate(
	post bbs.Post,
	thread bbs.Thread,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) discord.MessageUpdate {
	comps := RenderPostComponents(post, thread, resolveURL, post.ResNumber == 1, locale)
	flags := discord.MessageFlagIsComponentsV2
	return discord.MessageUpdate{
		Flags:           &flags,
		Components:      &comps,
		AllowedMentions: &discord.AllowedMentions{},
	}
}

// PostActionMenuOptions configures the ephemeral post action menu built from a post's menu accessory button.
type PostActionMenuOptions struct {
	Board             bbs.Board
	Thread            bbs.Thread
	Post              bbs.Post
	CanReply          bool
	HideReport        bool
	CanLocalMod       bool
	ShowGlobalModNote bool
}

// RenderPostActionMenu builds an ephemeral action menu containing reply, report, and conditional moderation controls.
func RenderPostActionMenu(opts PostActionMenuOptions, locale discord.Locale) discord.MessageCreate {
	scopeKey := "components.bbs.common.scope.local"
	color := ColorLocalBoard
	if opts.Board.Scope == bbs.ScopeGlobal {
		scopeKey = "components.bbs.common.scope.global"
		color = ColorGlobalBoard
	}
	scopeLabel := i18n.TranslateText(locale, scopeKey)
	boardName := TruncateRunes(bbs.ClearFormat(opts.Board.Name), 80)
	threadTitle := TruncateRunes(bbs.ClearFormat(opts.Thread.Title), 80)

	titleText := i18n.TranslateText(locale, "components.bbs.post_menu.title", map[string]any{
		"res": opts.Post.ResNumber,
	})

	var infoText string
	if opts.Post.AnonID != "" && !opts.Post.Abone {
		infoText = i18n.TranslateText(locale, "components.bbs.post_menu.info", map[string]any{
			"board":   boardName,
			"scope":   scopeLabel,
			"thread":  threadTitle,
			"res":     opts.Post.ResNumber,
			"anon_id": opts.Post.AnonID,
		})
	} else {
		infoText = i18n.TranslateText(locale, "components.bbs.post_menu.info_no_id", map[string]any{
			"board":  boardName,
			"scope":  scopeLabel,
			"thread": threadTitle,
			"res":    opts.Post.ResNumber,
		})
	}
	if opts.Post.Abone {
		infoText += "\n" + i18n.TranslateText(locale, "components.bbs.post_menu.aboned_note")
	}

	var userBtns []discord.InteractiveComponent
	if opts.CanReply {
		userBtns = append(userBtns, discord.NewPrimaryButton(
			TruncateRunes(i18n.TranslateText(locale, "components.bbs.post_menu.btn.reply"), MaxButtonLabelRunes),
			fmt.Sprintf("/bbs/post/reply/%s", opts.Post.ID),
		))
	}
	reportBtn := discord.NewDangerButton(
		TruncateRunes(i18n.TranslateText(locale, "components.bbs.post_menu.btn.report"), MaxButtonLabelRunes),
		fmt.Sprintf("/bbs/report/post/%s", opts.Post.ID),
	)
	reportBtn.Disabled = opts.HideReport
	userBtns = append(userBtns, reportBtn)

	subComps := []discord.ContainerSubComponent{
		discord.NewTextDisplay(titleText),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(infoText),
		discord.NewLargeSeparator(),
		discord.NewActionRow(userBtns...),
	}

	if opts.CanLocalMod && opts.Board.Scope == bbs.ScopeLocal {
		// Strict anonymity boundary: guild moderators only ever inspect local PosterHash, never AuthorUserID.
		modTitle := i18n.TranslateText(locale, "components.bbs.mod.local_panel_title")
		modInfo := i18n.TranslateText(locale, "components.bbs.post_menu.mod_info", map[string]any{
			"hash": opts.Post.PosterHash,
		})
		aboneBtn := discord.NewDangerButton(
			TruncateRunes(i18n.TranslateText(locale, "components.bbs.mod.btn.abone"), MaxButtonLabelRunes),
			fmt.Sprintf("/bbs/mod/abone/%s", opts.Post.ID),
		)
		aboneBtn.Disabled = opts.Post.Abone
		archiveBtn := discord.NewSecondaryButton(
			TruncateRunes(i18n.TranslateText(locale, "components.bbs.mod.btn.archive"), MaxButtonLabelRunes),
			fmt.Sprintf("/bbs/mod/archive/%s", opts.Thread.ID),
		)
		archiveBtn.Disabled = opts.Thread.Status == bbs.ThreadStatusArchived
		banBtn := discord.NewDangerButton(
			TruncateRunes(i18n.TranslateText(locale, "components.bbs.mod.btn.ban"), MaxButtonLabelRunes),
			fmt.Sprintf("/bbs/mod/ban/%s", opts.Post.ID),
		)
		subComps = append(subComps,
			discord.NewSmallSeparator(),
			discord.NewTextDisplay(modTitle),
			discord.NewTextDisplay(modInfo),
			discord.NewActionRow(aboneBtn, archiveBtn, banBtn),
		)
	} else if opts.ShowGlobalModNote {
		subComps = append(subComps,
			discord.NewSmallSeparator(),
			discord.NewTextDisplay(i18n.TranslateText(locale, "components.bbs.post_menu.global_mod_note")),
		)
	}

	return discord.NewMessageCreateV2(
		discord.NewContainer(subComps...).WithAccentColor(color),
	).WithEphemeral(true).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderLazyCatchupBanner builds the banner inserted after >>1 when mirroring a pre-existing global thread.
func RenderLazyCatchupBanner(threadID uuid.UUID, omittedFrom, omittedTo uint32, locale discord.Locale) discord.MessageCreate {
	bannerText := i18n.TranslateText(locale, "components.bbs.catchup.banner", map[string]any{
		"from": omittedFrom,
		"to":   omittedTo,
	})
	btnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.catchup.btn", map[string]any{
		"from": omittedFrom,
		"to":   omittedTo,
	}), MaxButtonLabelRunes)
	return discord.NewMessageCreateV2(
		discord.NewContainer(
			discord.NewTextDisplay(bannerText),
			discord.NewActionRow(
				discord.NewSecondaryButton(btnLabel, fmt.Sprintf("/bbs/reader/%s/%d", threadID, omittedFrom)),
			),
		).WithAccentColor(ColorNotice),
	).WithAllowedMentions(&discord.AllowedMentions{})
}

// ThreadControlPanelOptions configures whether reply/report buttons are enabled on the floating control panel.
type ThreadControlPanelOptions struct {
	CanPost   bool
	CanReport bool
}

// RenderThreadControlPanel creates the floating action panel placed at the bottom of active threads.
func RenderThreadControlPanel(mirrorID uuid.UUID, thread bbs.Thread, locale discord.Locale) discord.MessageCreate {
	return RenderThreadControlPanelWithOptions(mirrorID, thread, ThreadControlPanelOptions{
		CanPost:   true,
		CanReport: true,
	}, locale)
}

// RenderThreadControlPanelWithOptions builds the thread bottom control panel respecting remote read-only states.
func RenderThreadControlPanelWithOptions(mirrorID uuid.UUID, thread bbs.Thread, opts ThreadControlPanelOptions, locale discord.Locale) discord.MessageCreate {
	titleText := i18n.TranslateText(locale, "components.bbs.control_panel.title", map[string]any{
		"title": TruncateRunes(bbs.ClearFormat(thread.Title), 60),
		"count": thread.ResCount,
	})
	postBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.control_panel.btn.post"), MaxButtonLabelRunes)
	watchBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.control_panel.btn.watch"), MaxButtonLabelRunes)
	readerBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.control_panel.btn.reader"), MaxButtonLabelRunes)
	reportBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.control_panel.btn.report"), MaxButtonLabelRunes)

	postBtn := discord.NewPrimaryButton(postBtnLabel, fmt.Sprintf("/bbs/post/new/%s", mirrorID))
	postBtn.Disabled = !opts.CanPost
	reportBtn := discord.NewDangerButton(reportBtnLabel, fmt.Sprintf("/bbs/report/thread/%s", thread.ID))
	reportBtn.Disabled = !opts.CanReport

	container := discord.NewContainer(
		discord.NewTextDisplay(titleText),
		discord.NewSmallSeparator(),
		discord.NewActionRow(
			postBtn,
			discord.NewSecondaryButton(watchBtnLabel, fmt.Sprintf("/bbs/watch/toggle/%s", thread.ID)),
			discord.NewSecondaryButton(readerBtnLabel, fmt.Sprintf("/bbs/reader/%s/1", thread.ID)),
			reportBtn,
		),
	)
	return discord.NewMessageCreateV2(container).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderFederationAuthPrompt prompts the user to authorize and agree to an external Origin instance via browser OAuth2.
func RenderFederationAuthPrompt(label, authorizeURL, continueCustomID string, locale discord.Locale) discord.MessageCreate {
	title := i18n.TranslateText(locale, "components.bbs.federation.auth.title", map[string]any{
		"remote": bbs.ClearFormat(label),
	})
	body := i18n.TranslateText(locale, "components.bbs.federation.auth.body", map[string]any{
		"remote": bbs.ClearFormat(label),
	})
	authBtnLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.federation.auth.btn_authorize", map[string]any{
		"remote": bbs.ClearFormat(label),
	}), MaxButtonLabelRunes)

	btns := []discord.InteractiveComponent{
		discord.NewLinkButton(authBtnLabel, authorizeURL),
	}
	if continueCustomID != "" {
		contLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.federation.auth.btn_continue"), MaxButtonLabelRunes)
		btns = append(btns, discord.NewSecondaryButton(contLabel, continueCustomID))
	}

	return discord.NewMessageCreateV2(
		discord.NewContainer(
			discord.NewTextDisplay(title),
			discord.NewSmallSeparator(),
			discord.NewTextDisplay(body),
			discord.NewLargeSeparator(),
			discord.NewActionRow(btns...),
		).WithAccentColor(ColorGlobalBoard),
	).WithEphemeral(true).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderFederationAuthCompleted updates the ephemeral prompt once browser OAuth callback completes.
func RenderFederationAuthCompleted(label, continueCustomID string, locale discord.Locale) discord.MessageUpdate {
	title := i18n.TranslateText(locale, "components.bbs.federation.auth.completed_title")
	body := i18n.TranslateText(locale, "components.bbs.federation.auth.completed_body", map[string]any{
		"remote": bbs.ClearFormat(label),
	})
	subComps := []discord.ContainerSubComponent{
		discord.NewTextDisplay(title),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(body),
	}
	if continueCustomID != "" {
		contLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.federation.auth.btn_continue"), MaxButtonLabelRunes)
		subComps = append(subComps,
			discord.NewLargeSeparator(),
			discord.NewActionRow(discord.NewPrimaryButton(contLabel, continueCustomID)),
		)
	}
	return discord.NewMessageUpdateV2(
		discord.NewContainer(subComps...).WithAccentColor(ColorGlobalBoard),
	).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderOver1000Message builds the classic 1001 Over 1000 Thread notice.
func RenderOver1000Message(thread bbs.Thread, locale discord.Locale) discord.MessageCreate {
	life := time.Since(thread.CreatedAt).Round(time.Second)
	lifeStr := i18n.TranslateText(locale, "components.bbs.over1000.lifetime", map[string]any{
		"days":    int(life.Hours()) / 24,
		"hours":   int(life.Hours()) % 24,
		"minutes": int(life.Minutes()) % 60,
	})
	body := i18n.TranslateText(locale, "components.bbs.over1000.body", map[string]any{
		"max":  thread.Rules.Normalize().MaxRes,
		"life": lifeStr,
	})
	return discord.NewMessageCreateV2(
		discord.NewTextDisplay("1001 :1001:Over 1000 Thread"),
		discord.NewTextDisplay(body),
	).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderArchivedNotice builds the archive warehouse message when a thread locks.
func RenderArchivedNotice(locale discord.Locale) discord.MessageCreate {
	return discord.NewMessageCreateV2(
		discord.NewContainer(
			discord.NewTextDisplay(i18n.TranslateText(locale, "components.bbs.archived.notice")),
		).WithAccentColor(ColorNotice),
	).WithAllowedMentions(&discord.AllowedMentions{})
}

// ParseReaderJumpInput strictly parses user input from the jump modal ("85" or "l10") into a 1-based start res number.
func ParseReaderJumpInput(input string, totalRes uint32) (uint32, error) {
	if totalRes == 0 {
		return 0, bbs.ErrInvalidReaderJump
	}
	s := strings.ToLower(strings.TrimSpace(input))
	if s == "" {
		return 0, bbs.ErrInvalidReaderJump
	}
	if after, ok := strings.CutPrefix(s, "l"); ok {
		rest := after
		if rest == "" {
			return 0, bbs.ErrInvalidReaderJump
		}
		n, err := strconv.ParseUint(rest, 10, 32)
		if err != nil || n == 0 || uint32(n) > totalRes {
			return 0, bbs.ErrInvalidReaderJump
		}
		return totalRes - uint32(n) + 1, nil
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == 0 || uint32(n) > totalRes {
		return 0, bbs.ErrInvalidReaderJump
	}
	return uint32(n), nil
}

// MaxReaderPostsPerPage is the maximum number of posts that can fit in a single reader page
// given SafeReaderMaxComponents (32): 3 base + 4 first post + 5*5 additional posts = 32.
const MaxReaderPostsPerPage = 6

type readerPostRendered struct {
	header    string
	body      string
	mediaURLs []string
	runes     int
}

func buildReaderPostRendered(
	p bbs.Post,
	thread bbs.Thread,
	aboneBody string,
	maxRes uint32,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) readerPostRendered {
	header := RenderPostHeader(p, thread.Rules, locale)
	body := aboneBody
	var mediaURLs []string
	if !p.Abone {
		body = bbs.RenderFormattedBody(p.Body, maxRes, resolveURL)
		mediaURLs = bbs.ExtractMediaURLs(p.Body)
	}
	return readerPostRendered{
		header:    header,
		body:      body,
		mediaURLs: mediaURLs,
		runes:     utf8.RuneCountInString(header) + utf8.RuneCountInString(body),
	}
}

func readerTitleLine(thread bbs.Thread, locale discord.Locale) string {
	return i18n.TranslateText(locale, "components.bbs.reader.title", map[string]any{
		"title": TruncateRunes(bbs.ClearFormat(thread.Title), 80),
		"count": thread.ResCount,
	})
}

func renderEmptyReaderPage(titleLine string, locale discord.Locale) ([]discord.LayoutComponent, uint32, uint32) {
	c := discord.NewContainer(
		discord.NewTextDisplay(titleLine),
		discord.NewTextDisplay(i18n.TranslateText(locale, "components.bbs.reader.empty")),
	)
	return []discord.LayoutComponent{c}, 1, 1
}

func appendRenderedReaderPost(subComps []discord.ContainerSubComponent, postID uuid.UUID, rp readerPostRendered, shownCount int) []discord.ContainerSubComponent {
	if shownCount > 0 {
		subComps = append(subComps, discord.NewSmallSeparator())
	}
	subComps = append(subComps, buildPostSection(postID, rp.header, rp.body))
	if len(rp.mediaURLs) > 0 {
		items := make([]discord.MediaGalleryItem, 0, len(rp.mediaURLs))
		for _, u := range rp.mediaURLs {
			items = append(items, discord.MediaGalleryItem{Media: discord.UnfurledMediaItem{URL: u}})
		}
		subComps = append(subComps, discord.NewMediaGallery(items...))
	}
	return subComps
}

func buildReaderPageLayout(
	thread bbs.Thread,
	posts []bbs.Post,
	startIndex int,
	startRes uint32,
	endRes uint32,
	subComps []discord.ContainerSubComponent,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) []discord.LayoutComponent {
	atStart := startRes <= 1
	atEnd := endRes >= thread.ResCount

	prevCustomID := fmt.Sprintf("/bbs/reader/%s/prev-0", thread.ID)
	if startIndex > 0 {
		prevIdx := computeBackwardStartIndex(thread, posts, startIndex-1, resolveURL, locale)
		prevCustomID = fmt.Sprintf("/bbs/reader/%s/%d-%d", thread.ID, posts[prevIdx].ResNumber, posts[startIndex-1].ResNumber)
	}
	nextRes := min(endRes+1, thread.ResCount)
	nextCustomID := fmt.Sprintf("/bbs/reader/%s/next-end", thread.ID)
	if !atEnd {
		nextCustomID = fmt.Sprintf("/bbs/reader/%s/%d", thread.ID, nextRes)
	}

	firstBtn := discord.NewSecondaryButton(TruncateRunes(i18n.TranslateText(locale, "components.bbs.reader.btn.first"), MaxButtonLabelRunes), fmt.Sprintf("/bbs/reader/%s/first", thread.ID))
	firstBtn.Disabled = atStart
	prevBtn := discord.NewSecondaryButton(TruncateRunes(i18n.TranslateText(locale, "components.bbs.reader.btn.prev"), MaxButtonLabelRunes), prevCustomID)
	prevBtn.Disabled = atStart
	nextBtn := discord.NewSecondaryButton(TruncateRunes(i18n.TranslateText(locale, "components.bbs.reader.btn.next"), MaxButtonLabelRunes), nextCustomID)
	nextBtn.Disabled = atEnd
	latestBtn := discord.NewSecondaryButton(TruncateRunes(i18n.TranslateText(locale, "components.bbs.reader.btn.latest"), MaxButtonLabelRunes), fmt.Sprintf("/bbs/reader/%s/latest", thread.ID))
	latestBtn.Disabled = atEnd
	jumpBtn := discord.NewPrimaryButton(TruncateRunes(i18n.TranslateText(locale, "components.bbs.reader.btn.jump"), MaxButtonLabelRunes), fmt.Sprintf("/bbs/reader/jump/%s", thread.ID))

	navRow := discord.NewActionRow(firstBtn, prevBtn, nextBtn, latestBtn, jumpBtn)
	container := discord.NewContainer(subComps...).WithAccentColor(ColorNotice)
	return []discord.LayoutComponent{container, navRow}
}

// RenderReaderPage packs posts dynamically into a single ephemeral read.cgi view
// strictly bounded by SafeReaderTextDisplayRunes (3500) and SafeReaderMaxComponents (32).
func RenderReaderPage(
	thread bbs.Thread,
	posts []bbs.Post,
	startIndex int,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) (components []discord.LayoutComponent, startRes uint32, endRes uint32) {
	return RenderReaderPageBounded(thread, posts, startIndex, 0, resolveURL, locale)
}

// RenderReaderPageBounded packs posts into an ephemeral read.cgi view, stopping at maxEndRes when positive.
func RenderReaderPageBounded(
	thread bbs.Thread,
	posts []bbs.Post,
	startIndex int,
	maxEndRes uint32,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) (components []discord.LayoutComponent, startRes uint32, endRes uint32) {
	titleLine := readerTitleLine(thread, locale)
	if len(posts) == 0 {
		return renderEmptyReaderPage(titleLine, locale)
	}
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex >= len(posts) {
		startIndex = len(posts) - 1
	}

	usedRunes := utf8.RuneCountInString(titleLine)
	usedComponents := 3 // outer container + titleLine + separator

	subComps := []discord.ContainerSubComponent{
		discord.NewTextDisplay(titleLine),
		discord.NewSmallSeparator(),
	}

	aboneBody := i18n.TranslateText(locale, "components.bbs.post.abone_body")
	startRes = posts[startIndex].ResNumber
	endRes = startRes
	shownCount := 0
	maxRes := thread.Rules.Normalize().MaxRes

	for i := startIndex; i < len(posts); i++ {
		p := posts[i]
		if maxEndRes > 0 && p.ResNumber > maxEndRes && shownCount > 0 {
			break
		}
		rp := buildReaderPostRendered(p, thread, aboneBody, maxRes, resolveURL, locale)

		baseComps := 4 // section + header + body + menu accessory button
		if shownCount > 0 {
			baseComps = 5 // + small separator
		}
		totalComps := baseComps
		if len(rp.mediaURLs) > 0 {
			totalComps++
		}
		if shownCount > 0 && (usedRunes+rp.runes > SafeReaderTextDisplayRunes || usedComponents+totalComps > SafeReaderMaxComponents) {
			break
		}

		subComps = appendRenderedReaderPost(subComps, p.ID, rp, shownCount)
		usedRunes += rp.runes
		usedComponents += totalComps

		endRes = p.ResNumber
		shownCount++
	}

	return buildReaderPageLayout(thread, posts, startIndex, startRes, endRes, subComps, resolveURL, locale), startRes, endRes
}

// RenderLatestReaderPage packs and renders the latest page of a thread in a single pass,
// reusing the rendered post values computed during backward packing.
func RenderLatestReaderPage(
	thread bbs.Thread,
	posts []bbs.Post,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) (components []discord.LayoutComponent, startRes uint32, endRes uint32) {
	titleLine := readerTitleLine(thread, locale)
	if len(posts) == 0 {
		return renderEmptyReaderPage(titleLine, locale)
	}

	titleRunes := utf8.RuneCountInString(titleLine)
	aboneBody := i18n.TranslateText(locale, "components.bbs.post.abone_body")
	maxRes := thread.Rules.Normalize().MaxRes

	targetEndIdx := len(posts) - 1
	minCand := max(0, targetEndIdx-MaxReaderPostsPerPage+1)

	var revBuf [MaxReaderPostsPerPage]readerPostRendered
	lastRP := buildReaderPostRendered(posts[targetEndIdx], thread, aboneBody, maxRes, resolveURL, locale)
	revBuf[0] = lastRP
	count := 1

	usedRunes := titleRunes + lastRP.runes
	usedComponents := 3 + 4 // outer container + titleLine + top separator + single post section
	if len(lastRP.mediaURLs) > 0 {
		usedComponents++
	}

	best := targetEndIdx
	for cand := targetEndIdx - 1; cand >= minCand; cand-- {
		rp := buildReaderPostRendered(posts[cand], thread, aboneBody, maxRes, resolveURL, locale)
		addedComps := 5 // small separator + section + header + body + menu accessory button
		if len(rp.mediaURLs) > 0 {
			addedComps++
		}
		if usedRunes+rp.runes > SafeReaderTextDisplayRunes || usedComponents+addedComps > SafeReaderMaxComponents {
			break
		}
		usedRunes += rp.runes
		usedComponents += addedComps
		revBuf[count] = rp
		count++
		best = cand
	}

	subComps := make([]discord.ContainerSubComponent, 0, 2+count*3)
	subComps = append(subComps,
		discord.NewTextDisplay(titleLine),
		discord.NewSmallSeparator(),
	)
	for i := range count {
		postIdx := best + i
		rp := revBuf[count-1-i]
		subComps = appendRenderedReaderPost(subComps, posts[postIdx].ID, rp, i)
	}

	startRes = posts[best].ResNumber
	endRes = posts[targetEndIdx].ResNumber
	return buildReaderPageLayout(thread, posts, best, startRes, endRes, subComps, resolveURL, locale), startRes, endRes
}

// ComputeLatestReaderStartIndex determines the starting post index whose packed page reaches the end of posts.
func ComputeLatestReaderStartIndex(
	thread bbs.Thread,
	posts []bbs.Post,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) int {
	if len(posts) <= 1 {
		return 0
	}
	return computeBackwardStartIndex(thread, posts, len(posts)-1, resolveURL, locale)
}

func computeBackwardStartIndex(
	thread bbs.Thread,
	posts []bbs.Post,
	targetEndIdx int,
	resolveURL func(resNum uint32) (string, bool),
	locale discord.Locale,
) int {
	if len(posts) <= 1 || targetEndIdx <= 0 {
		return 0
	}
	if targetEndIdx >= len(posts) {
		targetEndIdx = len(posts) - 1
	}
	titleRunes := utf8.RuneCountInString(readerTitleLine(thread, locale))
	aboneBody := i18n.TranslateText(locale, "components.bbs.post.abone_body")
	maxRes := thread.Rules.Normalize().MaxRes

	lastRP := buildReaderPostRendered(posts[targetEndIdx], thread, aboneBody, maxRes, resolveURL, locale)
	usedRunes := titleRunes + lastRP.runes
	usedComponents := 3 + 4
	if len(lastRP.mediaURLs) > 0 {
		usedComponents++
	}

	minCand := max(0, targetEndIdx-MaxReaderPostsPerPage+1)
	best := targetEndIdx
	for cand := targetEndIdx - 1; cand >= minCand; cand-- {
		rp := buildReaderPostRendered(posts[cand], thread, aboneBody, maxRes, resolveURL, locale)
		addedComps := 5
		if len(rp.mediaURLs) > 0 {
			addedComps++
		}
		if usedRunes+rp.runes > SafeReaderTextDisplayRunes || usedComponents+addedComps > SafeReaderMaxComponents {
			break
		}
		usedRunes += rp.runes
		usedComponents += addedComps
		best = cand
	}
	return best
}

func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.Hostname() != ""
}

// ConsentURLButtons builds Discord link buttons for configured legal policy URLs.
func ConsentURLButtons(pm *bbs.PolicyManager, locale discord.Locale) []discord.InteractiveComponent {
	if pm == nil {
		return nil
	}
	termsLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.btn.terms"), MaxButtonLabelRunes)
	guideLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.btn.guidelines"), MaxButtonLabelRunes)
	privacyLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.btn.privacy"), MaxButtonLabelRunes)

	var urlButtons []discord.InteractiveComponent
	if isValidHTTPURL(pm.TermsURL) {
		urlButtons = append(urlButtons, discord.NewLinkButton(termsLabel, strings.TrimSpace(pm.TermsURL)))
	}
	if isValidHTTPURL(pm.GuidelinesURL) {
		urlButtons = append(urlButtons, discord.NewLinkButton(guideLabel, strings.TrimSpace(pm.GuidelinesURL)))
	}
	if isValidHTTPURL(pm.PrivacyPolicyURL) {
		urlButtons = append(urlButtons, discord.NewLinkButton(privacyLabel, strings.TrimSpace(pm.PrivacyPolicyURL)))
	}
	return urlButtons
}

// RenderConsentModal builds the policy consent modal with a 3-item required CheckboxGroup.
func RenderConsentModal(pm *bbs.PolicyManager, locale discord.Locale, actionToken string) discord.ModalCreate {
	if actionToken == "" {
		actionToken = "none"
	}
	verTok := bbs.PolicyVersionToken(pm.CurrentVersion)
	title := TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.title"), MaxModalTitleRunes)

	termsLabel := i18n.TranslateText(locale, "components.bbs.consent.btn.terms")
	guideLabel := i18n.TranslateText(locale, "components.bbs.consent.btn.guidelines")
	privacyLabel := i18n.TranslateText(locale, "components.bbs.consent.btn.privacy")

	infoLines := []string{
		i18n.TranslateText(locale, "components.bbs.consent.summary"),
		fmt.Sprintf("-# policy_version: %s", pm.CurrentVersion),
	}
	var docLinks []string
	if isValidHTTPURL(pm.TermsURL) {
		docLinks = append(docLinks, fmt.Sprintf("[%s](%s)", termsLabel, strings.TrimSpace(pm.TermsURL)))
	}
	if isValidHTTPURL(pm.GuidelinesURL) {
		docLinks = append(docLinks, fmt.Sprintf("[%s](%s)", guideLabel, strings.TrimSpace(pm.GuidelinesURL)))
	}
	if isValidHTTPURL(pm.PrivacyPolicyURL) {
		docLinks = append(docLinks, fmt.Sprintf("[%s](%s)", privacyLabel, strings.TrimSpace(pm.PrivacyPolicyURL)))
	}
	if len(docLinks) > 0 {
		infoLines = append(infoLines, strings.Join(docLinks, " | "))
	}
	infoLines = append(infoLines, i18n.TranslateText(locale, "components.bbs.consent.modal.doc_hint"))
	infoText := TruncateRunes(strings.Join(infoLines, "\n"), SafeTextDisplayRunesTotal)

	checkboxGroup := discord.CheckboxGroupComponent{
		CustomID: ConsentCheckboxGroupCustomID,
		Required: true,
		Options: []discord.CheckboxGroupOption{
			discord.NewCheckboxGroupOption(
				ConsentOptTerms,
				TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.opt.terms.label"), MaxCheckboxOptionTextRunes),
			).WithDescription(TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.opt.terms.desc"), MaxCheckboxOptionTextRunes)),
			discord.NewCheckboxGroupOption(
				ConsentOptGuidelines,
				TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.opt.guidelines.label"), MaxCheckboxOptionTextRunes),
			).WithDescription(TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.opt.guidelines.desc"), MaxCheckboxOptionTextRunes)),
			discord.NewCheckboxGroupOption(
				ConsentOptPrivacy,
				TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.opt.privacy.label"), MaxCheckboxOptionTextRunes),
			).WithDescription(TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.opt.privacy.desc"), MaxCheckboxOptionTextRunes)),
		},
	}.WithMinValues(3).WithMaxValues(3)

	label := discord.NewLabel(
		TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.checkbox_label"), MaxLabelTextRunes),
		checkboxGroup,
	).WithDescription(TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.modal.checkbox_desc"), MaxLabelDescriptionRunes))

	return discord.NewModalCreate(
		fmt.Sprintf("/bbs/consent/modal/%s/%s", verTok, actionToken),
		title,
		discord.NewTextDisplay(infoText),
		label,
	)
}

// RenderConsentGate builds the ephemeral policy consent UI (zero emojis) with URL link buttons and version-bound modal launcher CustomID.
func RenderConsentGate(pm *bbs.PolicyManager, locale discord.Locale, actionToken string) discord.MessageCreate {
	title := i18n.TranslateText(locale, "components.bbs.consent.title")
	summary := i18n.TranslateText(locale, "components.bbs.consent.summary")
	openLabel := TruncateRunes(i18n.TranslateText(locale, "components.bbs.consent.btn.open_modal"), MaxButtonLabelRunes)

	if actionToken == "" {
		actionToken = "none"
	}

	urlButtons := ConsentURLButtons(pm, locale)

	subComps := []discord.ContainerSubComponent{
		discord.NewTextDisplay(title),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(summary),
		discord.NewTextDisplayf("-# policy_version: %s", pm.CurrentVersion),
		discord.NewLargeSeparator(),
	}
	if len(urlButtons) > 0 {
		subComps = append(subComps, discord.NewActionRow(urlButtons...))
	}
	verTok := bbs.PolicyVersionToken(pm.CurrentVersion)
	subComps = append(subComps, discord.NewActionRow(
		discord.NewPrimaryButton(openLabel, fmt.Sprintf("/bbs/consent/open/%s/%s", verTok, actionToken)),
	))

	return discord.NewMessageCreateV2(
		discord.NewContainer(subComps...).WithAccentColor(ColorLocalBoard),
	).WithEphemeral(true).WithAllowedMentions(&discord.AllowedMentions{})
}

// RenderPolicyLinksView builds an ephemeral policy link panel pointing to the external legal document URLs.
func RenderPolicyLinksView(pm *bbs.PolicyManager, locale discord.Locale) discord.MessageCreate {
	title := i18n.TranslateText(locale, "components.bbs.consent.title")
	summary := i18n.TranslateText(locale, "components.bbs.consent.summary")

	subComps := []discord.ContainerSubComponent{
		discord.NewTextDisplay(title),
		discord.NewSmallSeparator(),
		discord.NewTextDisplay(summary),
		discord.NewTextDisplayf("-# policy_version: %s", pm.CurrentVersion),
	}
	if urlButtons := ConsentURLButtons(pm, locale); len(urlButtons) > 0 {
		subComps = append(subComps,
			discord.NewLargeSeparator(),
			discord.NewActionRow(urlButtons...),
		)
	}

	return discord.NewMessageCreateV2(
		discord.NewContainer(subComps...).WithAccentColor(ColorLocalBoard),
	).WithEphemeral(true).WithAllowedMentions(&discord.AllowedMentions{})
}
