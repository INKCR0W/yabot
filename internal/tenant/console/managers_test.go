package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/tenant/access"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

const managerID = 77

type grantedAccess struct {
	basis   access.Basis
	onBasis func()
}

func (g *grantedAccess) Basis(chatID, userID int64) access.Basis {
	if g.onBasis != nil {
		g.onBasis()
	}
	if chatID == fixtureChatID && userID == managerID {
		return g.basis
	}
	return access.None
}

func (g *grantedAccess) ChatsOf(userID int64) []int64 {
	if userID == managerID {
		return []int64{fixtureChatID, -7, -99}
	}
	return nil
}

// newManagerFixture answers lookups of the manager with status and shows user 5 as having left the group.
func newManagerFixture(t *testing.T, granted *grantedAccess, status *string) (*consoleFixture, *peerlist.Lists) {
	t.Helper()
	lists := startConsoleLists(t, openConsoleTestStore(t, peerlist.Migrations()), nil)
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		switch method := path.Base(r.URL.Path); {
		case method == "getChatMember" && r.FormValue("user_id") == fmt.Sprint(managerID):
			return telegramTestResponse(fmt.Sprintf(`{"ok":true,"result":{"user":{"id":%d},%s}}`, managerID, *status)), nil
		case method == "getChatMember":
			return telegramTestResponse(`{"ok":true,"result":{"status":"left","user":{"id":5,"first_name":"Ann"}}}`), nil
		case method == "getChat":
			return telegramTestResponse(applicantChat.body), nil
		case method == "getChatMemberCount":
			return telegramTestResponse(`{"ok":true,"result":3}`), nil
		default:
			return nil, errors.New("unexpected request " + method)
		}
	}}, func(d *Deps) {
		d.Lists = lists
		d.Summarizers = []contract.Summarizer{summarizeFunc(func(context.Context, int64, string) (contract.Summary, bool) {
			return contract.Summary{Feature: "guard", Title: "Verification"}, true
		})}
		d.Applications = fixtureApplications{days: 30, history: applicantHistory(nil)}
		d.Ads = fixtureAds{records: sampleAds}
		authorizer, err := authz.New(authz.Deps{Chats: d.Chats.(fixtureChats), Managers: granted, Reporter: unusedReporter{}, Sender: d.Sender, Now: d.Now})
		if err != nil {
			t.Fatal(err)
		}
		d.Authz = authorizer
	})
	return f, lists
}

const (
	statusMember  = `"status":"member"`
	statusLeft    = `"status":"left"`
	statusBanning = `"status":"administrator","can_restrict_members":true`
	statusLimited = `"status":"administrator","can_restrict_members":false`
)

func TestManagersReachOnlyRecordsAndTheBlacklist(t *testing.T) {
	open := []struct{ method, path, body string }{
		{http.MethodGet, detailPath, ""},
		{http.MethodGet, detailPath + "/members", ""},
		{http.MethodGet, detailPath + "/applications", ""},
		{http.MethodGet, detailPath + "/applicants/5", ""},
		{http.MethodGet, detailPath + "/names?ids=5", ""},
		{http.MethodGet, adsPath, ""},
		{http.MethodGet, adsPath + "/12", ""},
		{http.MethodPost, adsPath + "/12/delete", ""},
		{http.MethodPost, adsPath + "/12/ban", ""},
		{http.MethodPost, adsPath + "/12/dismiss", ""},
		{http.MethodGet, detailPath + "/peers/5", ""},
		{http.MethodGet, detailPath + "/blacklist", ""},
		{http.MethodPut, detailPath + "/blacklist/5", ""},
		{http.MethodDelete, detailPath + "/blacklist/5", ""},
		{http.MethodPost, detailPath + "/applicants/5/ban", ""},
	}
	closed := []struct{ method, path, body string }{
		{http.MethodGet, settingsURL, ""},
		{http.MethodPut, patchURL, `{"enabled":false}`},
		{http.MethodPost, copyURL, `{"to":-8}`},
		{http.MethodGet, detailPath + "/admins", ""},
		{http.MethodGet, detailPath + "/operators", ""},
		{http.MethodPut, detailPath + "/operators/5", ""},
		{http.MethodDelete, detailPath + "/operators/5", ""},
		{http.MethodGet, detailPath + "/managers", ""},
		{http.MethodPut, detailPath + "/managers/77", ""},
		{http.MethodDelete, detailPath + "/managers/5", ""},
		{http.MethodPost, detailPath + "/purge", `{"confirm":"Main room"}`},
	}
	for _, tc := range []struct {
		name    string
		basis   access.Basis
		status  string
		allowed bool
	}{
		{"listed member", access.Listed, statusMember, true},
		{"listed but left", access.Listed, statusLeft, false},
		{"administrator who may ban", access.Admin, statusBanning, true},
		{"administrator who no longer may ban", access.Admin, statusLimited, false},
		{"former administrator", access.Admin, statusMember, false},
		{"no access", access.None, statusBanning, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			granted := &grantedAccess{basis: tc.basis}
			f, _ := newManagerFixture(t, granted, &tc.status)
			authorization := signedAuthorization(managerID, "en", f.now)
			for _, route := range open {
				f.now = f.now.Add(time.Second) // Stay below the request limit.
				before := f.telegramCalls.Load()
				got := f.write(t, route.method, route.path, route.body, "", authorization).Code
				if want := map[bool]int{true: http.StatusOK, false: http.StatusForbidden}[tc.allowed]; got != want {
					t.Errorf("%s %s = %d, want %d", route.method, route.path, got, want)
				}
				if calls := f.telegramCalls.Load() - before; (calls > 0) != (tc.basis != access.None) {
					t.Errorf("%s %s made %d Telegram calls, want a live check exactly for people with access", route.method, route.path, calls)
				}
			}
			before := f.telegramCalls.Load()
			for _, route := range closed {
				f.now = f.now.Add(time.Second)
				if got := f.write(t, route.method, route.path, route.body, defaultETag, authorization).Code; got != http.StatusForbidden {
					t.Errorf("%s %s = %d, want 403", route.method, route.path, got)
				}
			}
			if calls := f.telegramCalls.Load() - before; calls != 0 {
				t.Errorf("owner routes made %d Telegram calls for someone else", calls)
			}
		})
	}
}

func TestManagerSeesTheGroupWithoutItsSettings(t *testing.T) {
	status := statusMember
	f, _ := newManagerFixture(t, &grantedAccess{basis: access.Listed}, &status)
	authorization := signedAuthorization(managerID, "en", f.now)
	var list struct {
		Chats, Shared []chatListEntry
		Stats         json.RawMessage
	}
	if err := json.Unmarshal(f.get(t, "/api/v1/me/chats", authorization, "en").Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Chats) != 0 || len(list.Shared) != 1 || list.Shared[0].ID != fixtureChatID || list.Stats != nil {
		t.Errorf("chat list = %+v, want only the usable shared group and no statistics", list)
	}
	var detail chatDetails
	if err := json.Unmarshal(f.get(t, detailPath, authorization, "en").Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Role != roleManager || len(detail.Summaries) != 0 {
		t.Errorf("detail = %+v, want the manager role and no summaries", detail)
	}
}

func TestNamesTellOnlyTheOwnerWhoIsOnAnAllowlist(t *testing.T) {
	for _, kind := range []peerlist.Kind{peerlist.Operators, peerlist.Managers} {
		status := statusMember
		f, lists := newManagerFixture(t, &grantedAccess{basis: access.Listed}, &status)
		f.console.deps.Applications = fixtureApplications{}
		if err := lists.Add(t.Context(), kind, fixtureChatID, 5, nil); err != nil {
			t.Fatal(err)
		}
		for userID, name := range map[int64]string{ownerID: "Ann", managerID: ""} {
			response := f.get(t, detailPath+"/names?ids=5", signedAuthorization(userID, "en", f.now), "en")
			assertResponse(t, response, http.StatusOK, `{"names":[{"id":5,"name":"`+name+`","username":""}]}`)
		}
	}
}

func TestManagerWriteStopsWhenAccessIsWithdrawn(t *testing.T) {
	// The last one still has a stored basis, but not the one that Telegram just confirmed.
	for _, left := range []access.Basis{access.None, access.Admin} {
		granted := &grantedAccess{basis: access.Listed}
		status := statusMember
		f, lists := newManagerFixture(t, granted, &status)
		if err := lists.Add(t.Context(), peerlist.Blacklist, fixtureChatID, 5, nil); err != nil {
			t.Fatal(err)
		}
		f.console.deps.Lists = withdrawingLists{lists, func() { granted.basis = left }}
		response := f.write(t, http.MethodDelete, detailPath+"/blacklist/5", "", "", signedAuthorization(managerID, "en", f.now))
		assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
		if !lists.Listed(peerlist.Blacklist, fixtureChatID, 5) {
			t.Errorf("the list changed with basis %d left", left)
		}
	}
}

// withdrawingLists takes the access away after authorization and before the write.
type withdrawingLists struct {
	peerLists
	withdraw func()
}

func (l withdrawingLists) Remove(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) (bool, error) {
	l.withdraw()
	return l.peerLists.Remove(ctx, kind, chatID, peerID, valid)
}

func TestOwnerPicksFromAdministrators(t *testing.T) {
	body := `{"ok":true,"result":[
		{"status":"creator","user":{"id":42,"first_name":"Owner"}},
		{"status":"administrator","user":{"id":6,"first_name":"Ann","last_name":"Lee","username":"ann"}},
		{"status":"administrator","user":{"id":7,"is_bot":true,"first_name":"Bot"}}]}`
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/getChatAdministrators") {
			return nil, errors.New("unexpected request")
		}
		if body == "" {
			return nil, errors.New("Telegram transport unavailable")
		}
		return telegramTestResponse(body), nil
	}}, nil)
	authorization := signedAuthorization(ownerID, "en", f.now)
	assertResponse(t, f.get(t, detailPath+"/admins", authorization, "en"), http.StatusOK, `{"admins":[{"id":6,"name":"Ann Lee","username":"ann"}]}`)
	for _, body = range []string{"", `{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked from the supergroup chat"}`} {
		assertResponse(t, f.get(t, detailPath+"/admins", authorization, "en"), http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
	}
}

type accessPatcher struct{ *settings.Registry }

func (accessPatcher) PermGroup(string) (string, bool) { return "", true }

func (accessPatcher) Patch(context.Context, string, int64, settings.Actor, map[string]json.RawMessage, string, func() bool) (settings.PatchResult, error) {
	return settings.PatchResult{ETag: `"1"`}, nil
}

type accessRefresh struct {
	fixtureChats
	refreshed *int
}

func (r accessRefresh) RefreshAdmins(context.Context, int64) { *r.refreshed++ }

func TestSavingAccessReadsAdministratorsAtOnce(t *testing.T) {
	refreshed := 0
	f := newConsoleFixture(t, fixtureOptions{}, func(d *Deps) {
		d.Chats = accessRefresh{d.Chats.(fixtureChats), &refreshed}
		d.Settings = accessPatcher{d.Settings.(*settings.Registry)}
	})
	for feature, want := range map[string]int{"guard": 0, access.Feature: 1} {
		refreshed = 0
		url := detailPath + "/settings/" + feature
		if got := f.write(t, http.MethodPut, url, `{"who":"admins"}`, defaultETag, signedAuthorization(ownerID, "en", f.now)).Code; got != http.StatusOK {
			t.Fatalf("saving %s = %d, want 200", feature, got)
		}
		if refreshed != want {
			t.Errorf("Probes after saving %s = %d, want %d", feature, refreshed, want)
		}
	}
}

// The stored owner may have transferred the group; only Telegram knows.
func TestFormerOwnerCannotAuthorizeOrBan(t *testing.T) {
	lists := startConsoleLists(t, openConsoleTestStore(t, peerlist.Migrations()), nil)
	f := newConsoleFixture(t, fixtureOptions{transport: func(*http.Request) (*http.Response, error) {
		return telegramTestResponse(`{"ok":true,"result":{"status":"administrator","user":{"id":42},"can_restrict_members":true}}`), nil
	}}, func(d *Deps) {
		d.Lists = lists
		authorizer, err := authz.New(authz.Deps{Chats: d.Chats.(fixtureChats), Reporter: ignoredReports{}, Sender: d.Sender, Now: d.Now})
		if err != nil {
			t.Fatal(err)
		}
		d.Authz = authorizer
	})
	for _, route := range []struct{ method, path string }{
		{http.MethodPut, "/managers/5"}, {http.MethodDelete, "/managers/5"}, {http.MethodPost, "/applicants/5/ban"},
	} {
		if got := f.write(t, route.method, detailPath+route.path, "", "", signedAuthorization(ownerID, "en", f.now)).Code; got != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403", route.method, route.path, got)
		}
	}
	if lists.Listed(peerlist.Managers, fixtureChatID, 5) || lists.Listed(peerlist.Blacklist, fixtureChatID, 5) {
		t.Error("a list changed")
	}
}

type ignoredReports struct{}

func (ignoredReports) ReportOwnerStale(int64) {}

func (ignoredReports) ReportMigrated(int64, int64) {}

func TestReadingAdministratorsReportsMigration(t *testing.T) {
	reported := &migratedChats{}
	f := newConsoleFixture(t, fixtureOptions{transport: func(*http.Request) (*http.Response, error) {
		return telegramTestResponse(`{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-10055}}`), nil
	}}, func(d *Deps) {
		reported.fixtureChats = d.Chats.(fixtureChats)
		d.Chats = reported
	})
	response := f.get(t, detailPath+"/admins", signedAuthorization(ownerID, "en", f.now), "en")
	if response.Code != http.StatusServiceUnavailable || reported.to != -10055 {
		t.Errorf("response = %d with migration to %d reported, want 503 and -10055", response.Code, reported.to)
	}
}

type migratedChats struct {
	fixtureChats
	to int64
}

func (c *migratedChats) ReportMigrated(_, to int64) { c.to = to }
