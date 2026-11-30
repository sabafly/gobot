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

package panels

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sabafly/gobot/internal/admin"
	"github.com/sabafly/gobot/internal/adminclient"
	"github.com/sabafly/gobot/tui/ui"
)

const (
	usersSearchPrompt     = "Search: "
	usersPageSize         = 50
	userModalEditTag      = "user.edit"
	userModalDeleteTag    = "user.delete"
	userModalPruneFormTag = "user.prune.form"
	userModalPruneExecTag = "user.prune.exec"
)

type usersLoadedMsg struct {
	Gen  uint64
	Resp admin.UsersResponse
	Err  error
}

type userDetailLoadedMsg struct {
	UserID string
	Resp   admin.UserDetailResponse
	Err    error
}

type userUpdatedMsg struct {
	Resp admin.UserDetailResponse
	Err  error
}

type userDeletedMsg struct {
	UserID string
	Err    error
}

type userPruneResultMsg struct {
	Req  admin.UserPruneRequest
	Resp admin.UserPruneResponse
	Err  error
}

// UsersPanel displays DB users and supports searching, editing, deleting, and dry-run orphan pruning.
type UsersPanel struct {
	theme            ui.Theme
	searchInput      textinput.Model
	searching        bool
	appliedQuery     string
	offset           int
	total            int64
	users            []admin.UserSummary
	availableLocales []string
	selectedIdx      int
	selectedID       string
	detail           *admin.UserDetailResponse
	detailVP         viewport.Model
	listGen          uint64
	loadingList      bool
	loadingDetail    bool
	mutating         bool
	errMsg           string

	formModal    ui.FormModal
	confirmModal ui.ConfirmModal
	width        int
	height       int
}

// NewUsersPanel constructs the Users management panel.
func NewUsersPanel(theme ui.Theme) *UsersPanel {
	vp := viewport.New(viewport.WithWidth(40), viewport.WithHeight(18))
	vp.SoftWrap = false
	return &UsersPanel{
		theme:       theme,
		searchInput: ui.NewRealCursorInput("name or user ID", 32),
		detailVP:    vp,
	}
}

func (p *UsersPanel) ID() string                           { return "users" }
func (p *UsersPanel) Title() string                        { return "Users" }
func (p *UsersPanel) RequiredPermission() admin.Permission { return admin.PermUsersRead }
func (p *UsersPanel) Close()                               {}

func (p *UsersPanel) CapturingInput() bool {
	return p.searching || p.formModal.Active || p.confirmModal.Active
}

func (p *UsersPanel) Cursor() *tea.Cursor {
	if p.formModal.Active {
		return p.formModal.Cursor(p.width, p.height, p.theme)
	}
	if !p.searching || p.confirmModal.Active || !p.searchInput.Focused() {
		return nil
	}
	c := p.searchInput.Cursor()
	if c == nil {
		return nil
	}
	cur := *c
	cur.X += lipgloss.Width(usersSearchPrompt)
	cur.Y += 1
	return &cur
}

func (p *UsersPanel) ShortHelp(ctx ui.PanelContext) []key.Binding {
	bindings := []key.Binding{
		key.NewBinding(key.WithKeys("j", "k"), key.WithHelp("j/k", "select")),
		key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "search")),
		key.NewBinding(key.WithKeys("n", "p"), key.WithHelp("n/p", "page")),
		key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh")),
	}
	if ctx.HasPerm(admin.PermUsersWrite) {
		bindings = append(bindings,
			key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit")),
			key.NewBinding(key.WithKeys("D"), key.WithHelp("D", "delete")),
			key.NewBinding(key.WithKeys("P"), key.WithHelp("P", "prune")),
		)
	}
	return bindings
}

func (p *UsersPanel) Init(ctx ui.PanelContext) tea.Cmd {
	p.loadingList = true
	return p.fetchUsersCmd(ctx.Client, p.appliedQuery, p.offset)
}

func (p *UsersPanel) Update(msg tea.Msg, ctx ui.PanelContext) (ui.Panel, tea.Cmd) {
	switch m := msg.(type) {
	case usersLoadedMsg:
		if m.Gen != p.listGen {
			return p, nil
		}
		p.loadingList = false
		if m.Err != nil {
			if adminclient.IsUnauthorized(m.Err) {
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Err} }
			}
			p.errMsg = m.Err.Error()
			p.rebuildDetail()
			return p, nil
		}
		p.errMsg = ""
		p.users = m.Resp.Users
		p.total = m.Resp.Total
		if len(m.Resp.AvailableLocales) > 0 {
			p.availableLocales = m.Resp.AvailableLocales
		}
		if len(p.users) == 0 {
			p.selectedIdx = 0
			p.selectedID = ""
			p.detail = nil
			p.rebuildDetail()
			return p, nil
		}
		if idx := p.findIndexByID(p.selectedID); idx >= 0 {
			p.selectedIdx = idx
		} else {
			if p.selectedIdx >= len(p.users) {
				p.selectedIdx = len(p.users) - 1
			}
			if p.selectedIdx < 0 {
				p.selectedIdx = 0
			}
			p.selectedID = p.users[p.selectedIdx].ID
		}
		p.loadingDetail = true
		p.rebuildDetail()
		return p, p.fetchUserDetailCmd(ctx.Client, p.selectedID)

	case userDetailLoadedMsg:
		if m.UserID != p.selectedID {
			return p, nil
		}
		p.loadingDetail = false
		if m.Err != nil {
			if adminclient.IsUnauthorized(m.Err) {
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Err} }
			}
			p.errMsg = m.Err.Error()
			p.rebuildDetail()
			return p, nil
		}
		resp := m.Resp
		p.detail = &resp
		if len(resp.AvailableLocales) > 0 {
			p.availableLocales = resp.AvailableLocales
		}
		p.rebuildDetail()
		return p, nil

	case userUpdatedMsg:
		p.mutating = false
		if m.Err != nil {
			if adminclient.IsUnauthorized(m.Err) {
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Err} }
			}
			return p, ui.ShowToastCmd(ui.ToastError, "User update failed: "+m.Err.Error())
		}
		resp := m.Resp
		p.detail = &resp
		p.selectedID = resp.User.ID
		for i := range p.users {
			if p.users[i].ID == resp.User.ID {
				p.users[i] = resp.User
				p.selectedIdx = i
				break
			}
		}
		p.rebuildDetail()
		return p, ui.ShowToastCmd(ui.ToastSuccess, fmt.Sprintf("Updated user %s", resp.User.ID))

	case userDeletedMsg:
		p.mutating = false
		if m.Err != nil {
			if adminclient.IsUnauthorized(m.Err) {
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Err} }
			}
			return p, ui.ShowToastCmd(ui.ToastError, "User delete failed: "+m.Err.Error())
		}
		p.loadingList = true
		return p, tea.Batch(
			p.fetchUsersCmd(ctx.Client, p.appliedQuery, p.offset),
			ui.ShowToastCmd(ui.ToastSuccess, fmt.Sprintf("Deleted user %s", m.UserID)),
		)

	case userPruneResultMsg:
		p.mutating = false
		if m.Err != nil {
			if adminclient.IsUnauthorized(m.Err) {
				return p, func() tea.Msg { return ui.UnauthorizedMsg{Err: m.Err} }
			}
			return p, ui.ShowToastCmd(ui.ToastError, "User prune failed: "+m.Err.Error())
		}
		if m.Resp.DryRun {
			if m.Resp.MatchedCount == 0 {
				return p, ui.ShowToastCmd(ui.ToastInfo, "No orphan users matched prune criteria.")
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "Matched orphan users: %d\nFilter: xp_zero_only=%v, older_than_days=%d\n\nPreview (up to 10):\n",
				m.Resp.MatchedCount, m.Resp.XPZeroOnly, m.Resp.OlderThanDay)
			limit := min(len(m.Resp.Candidates), 10)
			for i := 0; i < limit; i++ {
				c := m.Resp.Candidates[i]
				fmt.Fprintf(&sb, "- %s (%s) XP=%d\n", c.Name, c.ID, c.XP)
			}
			if m.Resp.MatchedCount > limit {
				fmt.Fprintf(&sb, "... and %d more", m.Resp.MatchedCount-limit)
			}
			p.confirmModal.Open(
				userModalPruneExecTag,
				"Confirm User Prune",
				sb.String(),
				fmt.Sprintf("Prune %d Users", m.Resp.MatchedCount),
				true,
				m.Req,
			)
			return p, nil
		}
		p.offset = 0
		p.loadingList = true
		return p, tea.Batch(
			p.fetchUsersCmd(ctx.Client, p.appliedQuery, 0),
			ui.ShowToastCmd(ui.ToastSuccess, fmt.Sprintf("Pruned %d orphan users", m.Resp.DeletedCount)),
		)

	}

	if p.formModal.Active {
		submitted, canceled, tag, vals, payload, cmd := p.formModal.Update(msg)
		if canceled {
			return p, cmd
		}
		if submitted {
			switch tag {
			case userModalEditTag:
				uid, _ := payload.(string)
				loc := strings.TrimSpace(vals["locale"])
				dm := vals["dm_enabled"] == "true"
				xpVal, err := strconv.ParseInt(strings.TrimSpace(vals["xp"]), 10, 64)
				if err != nil || xpVal < 0 {
					return p, ui.ShowToastCmd(ui.ToastError, "XP must be a non-negative integer")
				}
				p.mutating = true
				return p, p.updateUserCmd(ctx.Client, uid, admin.UpdateUserRequest{
					Locale:    &loc,
					DMEnabled: &dm,
					XP:        &xpVal,
				})
			case userModalPruneFormTag:
				xpZero := vals["xp_zero_only"] == "true"
				days := 0
				if raw := strings.TrimSpace(vals["older_than_days"]); raw != "" {
					v, err := strconv.Atoi(raw)
					if err != nil || v < 0 {
						return p, ui.ShowToastCmd(ui.ToastError, "Older Than Days must be >= 0")
					}
					days = v
				}
				p.mutating = true
				return p, p.pruneUsersCmd(ctx.Client, admin.UserPruneRequest{
					DryRun:        true,
					XPZeroOnly:    &xpZero,
					OlderThanDays: days,
				})
			}
		}
		return p, cmd
	}

	if p.confirmModal.Active {
		confirmed, canceled, tag, payload := p.confirmModal.Update(msg)
		if canceled {
			return p, nil
		}
		if confirmed {
			switch tag {
			case userModalDeleteTag:
				if u, ok := payload.(admin.UserSummary); ok {
					p.mutating = true
					return p, p.deleteUserCmd(ctx.Client, u.ID)
				}
			case userModalPruneExecTag:
				if req, ok := payload.(admin.UserPruneRequest); ok {
					req.DryRun = false
					p.mutating = true
					return p, p.pruneUsersCmd(ctx.Client, req)
				}
			}
		}
		return p, nil
	}

	switch m := msg.(type) {
	case tea.KeyPressMsg:
		if p.searching {
			switch m.String() {
			case "esc":
				p.searching = false
				p.searchInput.Blur()
				return p, nil
			case "enter":
				p.searching = false
				p.searchInput.Blur()
				p.appliedQuery = strings.TrimSpace(p.searchInput.Value())
				p.offset = 0
				p.loadingList = true
				return p, p.fetchUsersCmd(ctx.Client, p.appliedQuery, p.offset)
			}
			var cmd tea.Cmd
			p.searchInput, cmd = p.searchInput.Update(msg)
			return p, cmd
		}

		switch m.String() {
		case "/":
			p.searching = true
			return p, p.searchInput.Focus()
		case "c":
			if p.appliedQuery != "" || p.searchInput.Value() != "" {
				p.appliedQuery = ""
				p.searchInput.SetValue("")
				p.offset = 0
				p.loadingList = true
				return p, p.fetchUsersCmd(ctx.Client, "", 0)
			}
		case "r":
			p.loadingList = true
			return p, p.fetchUsersCmd(ctx.Client, p.appliedQuery, p.offset)
		case "n":
			if int64(p.offset+usersPageSize) < p.total {
				p.offset += usersPageSize
				p.selectedIdx = 0
				p.loadingList = true
				return p, p.fetchUsersCmd(ctx.Client, p.appliedQuery, p.offset)
			}
		case "p":
			if p.offset > 0 {
				p.offset = max(p.offset-usersPageSize, 0)
				p.selectedIdx = 0
				p.loadingList = true
				return p, p.fetchUsersCmd(ctx.Client, p.appliedQuery, p.offset)
			}
		case "j", "down":
			if p.selectedIdx < len(p.users)-1 {
				p.selectedIdx++
				p.selectedID = p.users[p.selectedIdx].ID
				p.loadingDetail = true
				p.rebuildDetail()
				return p, p.fetchUserDetailCmd(ctx.Client, p.selectedID)
			}
		case "k", "up":
			if p.selectedIdx > 0 {
				p.selectedIdx--
				p.selectedID = p.users[p.selectedIdx].ID
				p.loadingDetail = true
				p.rebuildDetail()
				return p, p.fetchUserDetailCmd(ctx.Client, p.selectedID)
			}
		case "J", "pgdown":
			p.detailVP.PageDown()
		case "K", "pgup":
			p.detailVP.PageUp()
		case "e":
			u, ok := p.selectedUser()
			if !ok {
				return p, nil
			}
			if !ctx.HasPerm(admin.PermUsersWrite) {
				return p, ui.ShowToastCmd(ui.ToastWarn, "Permission users.write required")
			}
			locales := p.availableLocales
			if len(locales) == 0 {
				locales = []string{"ja", "en-US"}
			}
			p.formModal.SetSize(p.width, p.height, p.theme)
			return p, p.formModal.Open(
				userModalEditTag,
				"Edit User Settings",
				fmt.Sprintf("User: %s (%s)", u.Name, u.ID),
				[]ui.FormField{
					{Key: "locale", Label: "Locale", Kind: ui.FieldCycle, Options: locales, Value: u.Locale},
					{Key: "dm_enabled", Label: "DM Notifications Enabled", Kind: ui.FieldBool, BoolVal: u.DMEnabled},
					{Key: "xp", Label: "XP (>= 0)", Kind: ui.FieldText, Value: strconv.FormatInt(u.XP, 10), Placeholder: "0"},
				},
				u.ID,
			)
		case "D":
			u, ok := p.selectedUser()
			if !ok {
				return p, nil
			}
			if !ctx.HasPerm(admin.PermUsersWrite) {
				return p, ui.ShowToastCmd(ui.ToastWarn, "Permission users.write required")
			}
			p.confirmModal.Open(
				userModalDeleteTag,
				"Delete User from Database",
				fmt.Sprintf("User: %s (%s)\nXP: %d\nThis permanently deletes the user row from the database.", u.Name, u.ID, u.XP),
				"Delete User",
				true,
				u,
			)
			return p, nil
		case "P":
			if !ctx.HasPerm(admin.PermUsersWrite) {
				return p, ui.ShowToastCmd(ui.ToastWarn, "Permission users.write required")
			}
			p.formModal.SetSize(p.width, p.height, p.theme)
			return p, p.formModal.Open(
				userModalPruneFormTag,
				"Prune Orphan Users (Dry-run)",
				"Only users with zero references in Members/Currency/Bet/BBS/Guilds/Sessions are eligible.",
				[]ui.FormField{
					{Key: "xp_zero_only", Label: "Only XP == 0", Kind: ui.FieldBool, BoolVal: true},
					{Key: "older_than_days", Label: "Older Than Days (0 = any)", Kind: ui.FieldText, Value: "0", Placeholder: "0"},
				},
				nil,
			)
		}
	}

	var cmd tea.Cmd
	p.detailVP, cmd = p.detailVP.Update(msg)
	return p, cmd
}

func (p *UsersPanel) View(width, height int) string {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	split := width >= 84
	listW := width - 2
	detailW := width - 2
	bodyH := max(height-2, 6)
	listInnerH := max(bodyH-4, 4)
	detailInnerH := max(bodyH-4, 4)
	if split {
		listW = max(width*46/100, 32)
		detailW = max(width-listW-1, 30)
	} else {
		listInnerH = max((bodyH/2)-3, 3)
		detailInnerH = max(bodyH-listInnerH-6, 4)
	}

	if p.width != width || p.height != height {
		p.width = width
		p.height = height
		ui.SetInputWidth(&p.searchInput, max(width-lipgloss.Width(usersSearchPrompt)-28, 16))
		p.detailVP.SetWidth(max(detailW-4, 20))
		p.detailVP.SetHeight(max(detailInnerH-1, 1))
		p.rebuildDetail()
	}

	if p.formModal.Active {
		return p.formModal.View(width, height, p.theme)
	}
	if p.confirmModal.Active {
		return p.confirmModal.View(width, height, p.theme)
	}

	status := p.theme.MutedText.Render(fmt.Sprintf("%d / %d users (offset %d)", len(p.users), p.total, p.offset))
	if p.loadingList {
		status = p.theme.BadgeInfo.Render("Loading...")
	} else if p.mutating {
		status = p.theme.BadgeWarn.Render("Updating...")
	}
	header := ui.TruncateWidth(p.theme.CardTitle.Render("Users")+"  "+status, width)

	prompt := p.theme.InputPrompt.Render(usersSearchPrompt)
	searchSuffix := ""
	if p.searching {
		searchSuffix = "  " + p.theme.MutedText.Render("(Enter apply, Esc cancel)")
	} else if p.appliedQuery != "" {
		searchSuffix = "  " + p.theme.MutedText.Render("(active; [c] clear)")
	}
	filterLine := prompt + p.searchInput.View() + searchSuffix
	if lipgloss.Width(filterLine) > width {
		avail := max(width-lipgloss.Width(prompt)-lipgloss.Width(searchSuffix), 1)
		filterLine = prompt + ui.TruncateWidth(p.searchInput.View(), avail) + searchSuffix
	}

	listInnerW := max(listW-4, 20)
	rows := make([]string, 0, listInnerH)
	if len(p.users) == 0 {
		msg := "No users found."
		if p.loadingList {
			msg = "Loading users..."
		} else if p.errMsg != "" {
			msg = "Error: " + p.errMsg
		}
		rows = append(rows, p.theme.MutedText.Render(ui.TruncateWidth(msg, listInnerW)))
	} else {
		start := 0
		if p.selectedIdx >= listInnerH {
			start = p.selectedIdx - listInnerH + 1
		}
		end := min(start+listInnerH, len(p.users))
		for i := start; i < end; i++ {
			u := p.users[i]
			dmFlag := "DM:on"
			if !u.DMEnabled {
				dmFlag = "DM:off"
			}
			line := fmt.Sprintf("%-18s %s XP:%d %s", ui.TruncateWidth(u.Name, 18), u.ID, u.XP, dmFlag)
			line = ui.TruncateWidth(line, listInnerW)
			if i == p.selectedIdx {
				rows = append(rows, p.theme.TableSelected.Width(listInnerW).Render(line))
			} else {
				rows = append(rows, p.theme.TableRow.Width(listInnerW).Render(line))
			}
		}
	}

	listBox := p.theme.Card.Width(listW).Height(listInnerH + 2).Render(strings.Join(rows, "\n"))
	detailBox := p.theme.Card.Width(detailW).Height(detailInnerH + 2).Render(p.detailVP.View())

	var body string
	if split {
		body = lipgloss.JoinHorizontal(lipgloss.Top, listBox, " ", detailBox)
	} else {
		body = lipgloss.JoinVertical(lipgloss.Left, listBox, detailBox)
	}
	return lipgloss.JoinVertical(lipgloss.Left, header, filterLine, body)
}

func (p *UsersPanel) selectedUser() (admin.UserSummary, bool) {
	if p.selectedIdx < 0 || p.selectedIdx >= len(p.users) {
		return admin.UserSummary{}, false
	}
	return p.users[p.selectedIdx], true
}

func (p *UsersPanel) findIndexByID(id string) int {
	if id == "" {
		return -1
	}
	for i, u := range p.users {
		if u.ID == id {
			return i
		}
	}
	return -1
}

func (p *UsersPanel) rebuildDetail() {
	wrapW := max(p.detailVP.Width(), 1)
	if p.errMsg != "" && len(p.users) == 0 {
		p.detailVP.SetContent(ui.WrapViewportText(p.theme.BadgeErr.Render("Error: "+p.errMsg), wrapW))
		return
	}
	u, ok := p.selectedUser()
	if !ok {
		p.detailVP.SetContent(ui.WrapViewportText(p.theme.MutedText.Render("Select a user to inspect."), wrapW))
		return
	}

	lines := []string{
		p.theme.CardTitle.Render(ui.FormatIDWithName(u.Name, u.ID)),
		"",
		fmt.Sprintf("%s %s", p.theme.Label.Render("User ID:"), u.ID),
		fmt.Sprintf("%s %s", p.theme.Label.Render("Name:"), u.Name),
		fmt.Sprintf("%s %s", p.theme.Label.Render("Locale:"), u.Locale),
		fmt.Sprintf("%s %d", p.theme.Label.Render("XP:"), u.XP),
		fmt.Sprintf("%s %v", p.theme.Label.Render("DM Enabled:"), u.DMEnabled),
		fmt.Sprintf("%s %s", p.theme.Label.Render("Created At:"), u.CreatedAt.Local().Format("2006-01-02 15:04:05")),
	}
	if p.loadingDetail {
		lines = append(lines, "", p.theme.BadgeInfo.Render("Loading reference counts..."))
	} else if p.detail != nil && p.detail.User.ID == u.ID {
		d := p.detail
		lines = append(lines,
			"",
			p.theme.CardTitle.Render("Database References"),
			fmt.Sprintf("%s %d", p.theme.Label.Render("Guild Memberships:"), d.MemberCount),
			fmt.Sprintf("%s %d", p.theme.Label.Render("Currency Rows:"), d.CurrencyCount),
			fmt.Sprintf("%s %d", p.theme.Label.Render("Owned Guilds:"), d.OwnedGuildCount),
			fmt.Sprintf("%s %d", p.theme.Label.Render("BBS Posts:"), d.BBSPostCount),
			fmt.Sprintf("%s %d", p.theme.Label.Render("Admin Sessions:"), d.ActiveSessionCount),
		)
	}
	lines = append(lines, "", p.theme.MutedText.Render("[e] Edit  [D] Delete  [P] Prune Orphans"))
	p.detailVP.SetContent(ui.WrapViewportText(strings.Join(lines, "\n"), wrapW))
	p.detailVP.GotoTop()
}

func (p *UsersPanel) fetchUsersCmd(client *adminclient.Client, query string, offset int) tea.Cmd {
	p.listGen++
	gen := p.listGen
	return func() tea.Msg {
		if client == nil {
			return usersLoadedMsg{Gen: gen, Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := client.ListUsers(ctx, query, usersPageSize, offset)
		return usersLoadedMsg{Gen: gen, Resp: resp, Err: err}
	}
}

func (p *UsersPanel) fetchUserDetailCmd(client *adminclient.Client, userID string) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return userDetailLoadedMsg{UserID: userID, Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := client.GetUser(ctx, userID)
		return userDetailLoadedMsg{UserID: userID, Resp: resp, Err: err}
	}
}

func (p *UsersPanel) updateUserCmd(client *adminclient.Client, userID string, req admin.UpdateUserRequest) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return userUpdatedMsg{Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := client.UpdateUser(ctx, userID, req)
		return userUpdatedMsg{Resp: resp, Err: err}
	}
}

func (p *UsersPanel) deleteUserCmd(client *adminclient.Client, userID string) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return userDeletedMsg{UserID: userID, Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := client.DeleteUser(ctx, userID)
		return userDeletedMsg{UserID: userID, Err: err}
	}
}

func (p *UsersPanel) pruneUsersCmd(client *adminclient.Client, req admin.UserPruneRequest) tea.Cmd {
	return func() tea.Msg {
		if client == nil {
			return userPruneResultMsg{Req: req, Err: fmt.Errorf("admin client not initialized")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		resp, err := client.PruneUsers(ctx, req)
		return userPruneResultMsg{Req: req, Resp: resp, Err: err}
	}
}
