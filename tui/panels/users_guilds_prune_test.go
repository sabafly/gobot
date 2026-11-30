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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sabafly/gobot/internal/admin"
	"github.com/sabafly/gobot/internal/adminclient"
	"github.com/sabafly/gobot/tui/ui"
)

func TestGuildsPanel_EditLeaveDeleteAndPrune(t *testing.T) {
	var (
		mu          sync.Mutex
		patchReqs   []admin.UpdateGuildRequest
		leaveCalls  int
		deleteCalls int
		pruneReqs   []admin.GuildPruneRequest
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/guilds":
			_ = json.NewEncoder(w).Encode(admin.GuildsResponse{
				Guilds: []admin.GuildSummary{{
					ID:               "10001",
					Name:             "Alpha Guild",
					MemberCount:      42,
					Cached:           true,
					InDB:             true,
					LocaleOverride:   "ja",
					BBSEnabled:       true,
					BumpEnabled:      true,
					UpEnabled:        false,
					LevelingDisabled: false,
				}},
				AvailableLocales: []string{"ja", "en-US"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/guilds/10001":
			_ = json.NewEncoder(w).Encode(admin.GuildDetailResponse{
				Guild: admin.GuildSummary{
					ID:               "10001",
					Name:             "Alpha Guild",
					MemberCount:      42,
					Cached:           true,
					InDB:             true,
					LocaleOverride:   "ja",
					BBSEnabled:       true,
					BumpEnabled:      true,
					UpEnabled:        false,
					LevelingDisabled: false,
				},
				AvailableLocales: []string{"ja", "en-US"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/guilds/10001":
			var req admin.UpdateGuildRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			patchReqs = append(patchReqs, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(admin.GuildDetailResponse{
				Guild: admin.GuildSummary{ID: "10001", Name: "Alpha Guild", InDB: true},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/guilds/10001/leave":
			mu.Lock()
			leaveCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(admin.GuildLeaveResponse{GuildID: "10001", Left: true})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/guilds/10001":
			mu.Lock()
			deleteCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(admin.GuildDeleteResponse{GuildID: "10001", Deleted: true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/guilds/prune":
			var req admin.GuildPruneRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			pruneReqs = append(pruneReqs, req)
			mu.Unlock()
			resp := admin.GuildPruneResponse{
				DryRun:       req.DryRun,
				MatchedCount: 1,
				Candidates:   []admin.GuildPruneCandidate{{ID: "99999", Name: "Stale Guild"}},
			}
			if !req.DryRun {
				resp.DeletedCount = 1
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sCtx := ui.PanelContext{
		Client:  adminclient.New(srv.URL, "tok"),
		BaseURL: srv.URL,
		Principal: admin.PrincipalInfo{
			UserID:      "1001",
			Role:        admin.RoleSuperAdmin,
			Permissions: admin.AllPermissions(),
		},
	}

	var p ui.Panel = NewGuildsPanel(ui.DefaultTheme())
	cmd := p.Init(sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	_ = p.View(120, 32)

	// Edit modal ('e') -> move to BumpEnabled (2x Down), toggle with Space, submit with Enter.
	// Unchanged fields (like BBSEnabled) must remain nil in the PATCH payload.
	p, _ = p.Update(tea.KeyPressMsg{Code: 'e', Text: "e"}, sCtx)
	vEdit := p.View(120, 32)
	if !strings.Contains(vEdit, "Edit Guild Settings") || !strings.Contains(vEdit, "Leveling Disabled") {
		t.Fatalf("expected guild edit modal, got:\n%s", vEdit)
	}
	p, _ = p.Update(tea.KeyPressMsg{Code: tea.KeyDown}, sCtx)
	p, _ = p.Update(tea.KeyPressMsg{Code: tea.KeyDown}, sCtx)
	p, _ = p.Update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}, sCtx)
	p, cmd = p.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	mu.Lock()
	gotPatches := append([]admin.UpdateGuildRequest(nil), patchReqs...)
	mu.Unlock()
	if len(gotPatches) != 1 || gotPatches[0].BumpEnabled == nil || *gotPatches[0].BumpEnabled || gotPatches[0].BBSEnabled != nil {
		t.Fatalf("expected 1 PATCH with only BumpEnabled=false (BBSEnabled=nil), got %+v", gotPatches)
	}

	// Leave ('X') -> confirm ('y').
	p, _ = p.Update(tea.KeyPressMsg{Code: 'X', Text: "X"}, sCtx)
	p, cmd = p.Update(tea.KeyPressMsg{Code: 'y', Text: "y"}, sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	mu.Lock()
	gotLeaves := leaveCalls
	mu.Unlock()
	if gotLeaves != 1 {
		t.Fatalf("expected 1 leave call, got %d", gotLeaves)
	}

	// Delete ('D') -> confirm ('y').
	p, _ = p.Update(tea.KeyPressMsg{Code: 'D', Text: "D"}, sCtx)
	p, cmd = p.Update(tea.KeyPressMsg{Code: 'y', Text: "y"}, sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	mu.Lock()
	gotDeletes := deleteCalls
	mu.Unlock()
	if gotDeletes != 1 {
		t.Fatalf("expected 1 delete call, got %d", gotDeletes)
	}

	// Prune ('P') -> dry-run -> confirm ('y') -> execute.
	p, cmd = p.Update(tea.KeyPressMsg{Code: 'P', Text: "P"}, sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	vConfirm := p.View(120, 32)
	if !strings.Contains(vConfirm, "Confirm Guild Prune") || !strings.Contains(vConfirm, "Stale Guild") {
		t.Fatalf("expected guild prune confirm modal with candidate preview, got:\n%s", vConfirm)
	}
	p, cmd = p.Update(tea.KeyPressMsg{Code: 'y', Text: "y"}, sCtx)
	_, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	mu.Lock()
	gotPrunes := append([]admin.GuildPruneRequest(nil), pruneReqs...)
	mu.Unlock()
	if len(gotPrunes) != 2 || !gotPrunes[0].DryRun || gotPrunes[1].DryRun || len(gotPrunes[1].CandidateIDs) != 1 || gotPrunes[1].CandidateIDs[0] != "99999" {
		t.Fatalf("expected [dry_run=true, dry_run=false with candidate_ids=[99999]] prune sequence, got %+v", gotPrunes)
	}
}

func TestUsersPanel_ListEditDeletePruneAndRBAC(t *testing.T) {
	now := time.Now().UTC()
	var (
		mu          sync.Mutex
		patchReqs   []admin.UpdateUserRequest
		deleteCalls int
		pruneReqs   []admin.UserPruneRequest
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/users":
			_ = json.NewEncoder(w).Encode(admin.UsersResponse{
				Users: []admin.UserSummary{{
					ID:        "20001",
					Name:      "UserTaro",
					Locale:    "ja",
					DMEnabled: true,
					XP:        120,
					CreatedAt: now,
				}},
				Total:            1,
				AvailableLocales: []string{"ja", "en-US"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/users/20001":
			_ = json.NewEncoder(w).Encode(admin.UserDetailResponse{
				User: admin.UserSummary{
					ID:        "20001",
					Name:      "UserTaro",
					Locale:    "ja",
					DMEnabled: true,
					XP:        120,
					CreatedAt: now,
				},
				AvailableLocales: []string{"ja", "en-US"},
				MemberCount:      1,
				BBSPostCount:     3,
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/users/20001":
			var req admin.UpdateUserRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			patchReqs = append(patchReqs, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(admin.UserDetailResponse{
				User: admin.UserSummary{ID: "20001", Name: "UserTaro", Locale: "ja", DMEnabled: true, XP: 120},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/users/20001":
			mu.Lock()
			deleteCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(admin.UserDeleteResponse{UserID: "20001", Deleted: true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/users/prune":
			var req admin.UserPruneRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			pruneReqs = append(pruneReqs, req)
			mu.Unlock()
			resp := admin.UserPruneResponse{
				DryRun:       req.DryRun,
				XPZeroOnly:   true,
				MatchedCount: 1,
				Candidates:   []admin.UserPruneCandidate{{ID: "30001", Name: "OrphanUser", XP: 0, CreatedAt: now}},
			}
			if !req.DryRun {
				resp.DeletedCount = 1
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sCtx := ui.PanelContext{
		Client:  adminclient.New(srv.URL, "tok"),
		BaseURL: srv.URL,
		Principal: admin.PrincipalInfo{
			UserID:      "1001",
			Role:        admin.RoleSuperAdmin,
			Permissions: admin.AllPermissions(),
		},
	}
	vCtx := ui.PanelContext{
		Client:  adminclient.New(srv.URL, "tok-viewer"),
		BaseURL: srv.URL,
		Principal: admin.PrincipalInfo{
			UserID:      "1002",
			Role:        admin.RoleViewer,
			Permissions: []admin.Permission{admin.PermUsersRead},
		},
	}

	var p ui.Panel = NewUsersPanel(ui.DefaultTheme())
	cmd := p.Init(sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	v := p.View(120, 32)
	if !strings.Contains(v, "UserTaro") || !strings.Contains(v, "3") {
		t.Fatalf("expected user list and detail with references, got:\n%s", v)
	}

	// Viewer cannot open edit or delete or prune modals.
	p, _ = p.Update(tea.KeyPressMsg{Code: 'e', Text: "e"}, vCtx)
	if p.CapturingInput() {
		t.Fatal("viewer must not open user edit modal")
	}
	p, _ = p.Update(tea.KeyPressMsg{Code: 'D', Text: "D"}, vCtx)
	if p.CapturingInput() {
		t.Fatal("viewer must not open user delete modal")
	}
	p, _ = p.Update(tea.KeyPressMsg{Code: 'P', Text: "P"}, vCtx)
	if p.CapturingInput() {
		t.Fatal("viewer must not open user prune modal")
	}

	// Super admin edit ('e') -> submit.
	p, _ = p.Update(tea.KeyPressMsg{Code: 'e', Text: "e"}, sCtx)
	vEdit := p.View(120, 32)
	if !strings.Contains(vEdit, "Edit User") {
		t.Fatalf("expected user edit modal, got:\n%s", vEdit)
	}
	p, cmd = p.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	mu.Lock()
	gotPatches := len(patchReqs)
	mu.Unlock()
	if gotPatches != 1 {
		t.Fatalf("expected 1 PATCH user request, got %d", gotPatches)
	}

	// Delete ('D') -> confirm ('y').
	p, _ = p.Update(tea.KeyPressMsg{Code: 'D', Text: "D"}, sCtx)
	p, cmd = p.Update(tea.KeyPressMsg{Code: 'y', Text: "y"}, sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	mu.Lock()
	gotDeletes := deleteCalls
	mu.Unlock()
	if gotDeletes != 1 {
		t.Fatalf("expected 1 DELETE user call, got %d", gotDeletes)
	}

	// Prune ('P') -> submit form (dry-run) -> confirm ('y') -> execute.
	p, _ = p.Update(tea.KeyPressMsg{Code: 'P', Text: "P"}, sCtx)
	vPruneForm := p.View(120, 32)
	if !strings.Contains(vPruneForm, "Prune Orphan Users (Dry-run)") {
		t.Fatalf("expected user prune form modal, got:\n%s", vPruneForm)
	}
	p, cmd = p.Update(tea.KeyPressMsg{Code: tea.KeyEnter}, sCtx)
	p, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	vPruneConfirm := p.View(120, 32)
	if !strings.Contains(vPruneConfirm, "Confirm") || !strings.Contains(vPruneConfirm, "OrphanUser") {
		t.Fatalf("expected user prune confirm modal with candidate, got:\n%s", vPruneConfirm)
	}
	p, cmd = p.Update(tea.KeyPressMsg{Code: 'y', Text: "y"}, sCtx)
	_, _ = pumpPanelCmd(t, p, sCtx, cmd, 300*time.Millisecond)
	mu.Lock()
	gotPrunes := append([]admin.UserPruneRequest(nil), pruneReqs...)
	mu.Unlock()
	if len(gotPrunes) != 2 || !gotPrunes[0].DryRun || gotPrunes[1].DryRun {
		t.Fatalf("expected [dry_run=true, dry_run=false] user prune sequence, got %+v", gotPrunes)
	}
}
