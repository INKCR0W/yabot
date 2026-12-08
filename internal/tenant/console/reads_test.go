package console

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	testToken   = "123:console-fixture"
	ownerID     = 42
	otherUserID = 84
	detailPath  = "/api/v1/chats/-1001234567890"
	settingsURL = detailPath + "/settings"
	listPath    = "/api/v1/me/chats"
	privacyPath = "/api/v1/privacy"
)

func TestReadResponses(t *testing.T) {
	var calls []string
	summaryFor := func(feature string, shown bool, lines []string) contract.Summarizer {
		return summarizeFunc(func(ctx context.Context, id int64, lang string) (contract.Summary, bool) {
			calls = append(calls, feature)
			if id != -1001234567890 || lang != i18n.ZhHans || ctx.Err() != nil {
				t.Errorf("summary arguments: chat ID %d, language %q, context error %v", id, lang, ctx.Err())
			}
			return contract.Summary{Feature: feature, Title: "Summary " + feature, Lines: lines}, shown
		})
	}
	lines := []string{"Enabled", "Ready"}
	hidden := summaryFor("hidden", false, []string{"Skipped"})
	summarizers := []contract.Summarizer{
		summaryFor("guard", true, lines),
		summarizeFunc(func(ctx context.Context, id int64, lang string) (contract.Summary, bool) {
			lines[0] = "Reused by the next callback"
			return hidden.Summary(ctx, id, lang)
		}),
		summaryFor("extra", true, nil),
	}
	f := newReadFixture(t, func(d *Deps) {
		d.Summarizers = summarizers
		registry := d.Settings.(*settings.Registry)
		d.Settings = renderOverride{registry, func(id int64, lang string) settings.Schema {
			schema := registry.Render(id, lang)
			if id == -1001234567890 {
				schema.Specs[0].Values["enabled"] = json.RawMessage(`false`)
				schema.Specs[0].ETag = `"0123456789abcdef0123456789abcdef"`
			}
			return schema
		}}
	})
	summarizers[0] = nil
	for _, test := range []struct {
		name, path, response string
		userID               int64
	}{
		{"owned chats in numeric order", listPath, `{"chats":[
			{"id":-1001234567890,"title":"Main room","type":"supergroup","state":"active","guard_assigned":true},
			{"id":-8,"title":"News channel","type":"channel","state":"degraded","guard_assigned":false},
			{"id":-7,"title":"A new room","type":"group","state":"onboarding","guard_assigned":false}
		],"maintainer":false,"language":""}`, ownerID},
		{"no owned chats", listPath, `{"chats":[],"maintainer":false,"language":""}`, otherUserID},
		{"chat information and summaries", detailPath, `{
			"id":-1001234567890,"title":"Main room","state":"active","guard_assigned":true,
			"bot_rights":{"manage_chat":true,"delete_messages":false,"restrict_members":true,"invite_users":true,
				"pin_messages":false,"promote_members":false,"change_info":true},
			"summaries":[{"feature":"guard","title":"Summary guard","lines":["Enabled","Ready"]},
				{"feature":"extra","title":"Summary extra","lines":[]}]
		}`, ownerID},
		{"localized settings schema", settingsURL, `{"schema_version":1,"specs":[{
			"feature":"guard","title":"验证","groups":[{"id":"general","title":"常规"}],
			"fields":[{"key":"enabled","type":"bool","label":"启用","help":"开启验证。","group":"general","default":true},
				{"key":"mode","type":"enum","label":"模式","group":"general","default":"strict",
					"options":[{"value":"strict","label":"严格"}],"visible_if":{"all":[{"field":"enabled","eq":true}]}}],
			"values":{"enabled":false,"mode":"strict"},"etag":"\"0123456789abcdef0123456789abcdef\""
		}]}`, ownerID},
	} {
		t.Run(test.name, func(t *testing.T) {
			authorization := signedAuthorization(test.userID, "zh-CN", f.now.Add(-24*time.Hour))
			assertResponse(t, f.get(t, test.path, authorization, "en"), http.StatusOK, test.response)
		})
	}
	if want := []string{"guard", "hidden", "extra"}; !slices.Equal(calls, want) {
		t.Errorf("summary calls = %v, want %v", calls, want)
	}
}

func TestReadErrors(t *testing.T) {
	f := newReadFixture(t, nil)
	tampered := strings.Replace(signedAuthorization(ownerID, "zh-Hans", f.now), "start_param=c-1001234567890", "start_param=c-7", 1)
	for _, test := range []struct {
		name, path, authorization, acceptLanguage, code, message string
		status                                                   int
	}{
		{"invalid signature", listPath, tampered, "en", "unauthorized", "Authentication failed.", 401},
		{"expired", settingsURL, signedAuthorization(ownerID, "en", f.now.Add(-24*time.Hour-time.Second)), "zh-Hans", "unauthorized", "身份验证失败。", 401},
		{"old privacy route removed", "/api/v1/me/privacy", "", "en", "not_found", "Not found.", 404},
		{"missing authentication on detail", detailPath, "", "en", "unauthorized", "Authentication failed.", 401},
		{"non-owner in Chinese", detailPath, signedAuthorization(otherUserID, "zh-Hans", f.now), "en", "forbidden", "没有访问权限。", 403},
		{"non-owner in English", settingsURL, signedAuthorization(otherUserID, "en", f.now), "zh-Hans", "forbidden", "Access denied.", 403},
		{"missing chat", "/api/v1/chats/-1", signedAuthorization(ownerID, "en", f.now), "en", "forbidden", "Access denied.", 403},
		{"owner of onboarding chat", "/api/v1/chats/-7", signedAuthorization(ownerID, "en", f.now), "en", "bot_not_admin", "The bot must be a chat administrator.", 403},
		{"settings of onboarding chat", "/api/v1/chats/-7/settings", signedAuthorization(ownerID, "en", f.now), "en", "bot_not_admin", "The bot must be a chat administrator.", 403},
		{"non-owner of onboarding chat", "/api/v1/chats/-7", signedAuthorization(otherUserID, "en", f.now), "en", "forbidden", "Access denied.", 403},
		{"nonnumeric id", "/api/v1/chats/abc", signedAuthorization(ownerID, "en", f.now), "en", "bad_request", "Invalid request.", 400},
		{"out-of-range id", "/api/v1/chats/9223372036854775808/settings", signedAuthorization(ownerID, "en", f.now), "en", "bad_request", "Invalid request.", 400},
		{"unknown API route", detailPath + "/unknown", "", "en", "not_found", "Not found.", 404},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.get(t, test.path, test.authorization, test.acceptLanguage)
			assertResponse(t, response, test.status, errorJSON(test.code, test.message))
		})
	}
}

func TestListChatsReportsMaintainer(t *testing.T) {
	f := newReadFixture(t, func(d *Deps) {
		d.Maintainer = func(userID int64) bool { return userID == otherUserID || userID == ownerID }
	})
	for _, tc := range []struct {
		name string
		id   int64
		want string
	}{
		{"maintainer", otherUserID, `{"chats":[],"maintainer":true,"language":""}`},
		{"maintainer with owned chats", ownerID, `{"chats":[
			{"id":-1001234567890,"title":"Main room","type":"supergroup","state":"active","guard_assigned":true},
			{"id":-8,"title":"News channel","type":"channel","state":"degraded","guard_assigned":false},
			{"id":-7,"title":"A new room","type":"group","state":"onboarding","guard_assigned":false}
		],"maintainer":true,"language":""}`},
		{"ordinary user", otherUserID + 1, `{"chats":[],"maintainer":false,"language":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorization := signedAuthorization(tc.id, "en", f.now)
			assertResponse(t, f.get(t, listPath, authorization, "en"), http.StatusOK, tc.want)
		})
	}
}

func TestAdministratorWithViewGrantCanReadChat(t *testing.T) {
	f := newReadFixture(t, func(d *Deps) {
		snapshot := d.Chats.(fixtureChats)[0]
		snapshot.Title = "Authorized room"
		d.Authz = administratorViews{Authz: d.Authz.(*authz.Authz), chat: snapshot}
	})
	authorization := signedAuthorization(otherUserID, "en", f.now)
	for _, test := range []struct{ name, path, response string }{
		{"details", detailPath, `{
			"id":-1001234567890,"title":"Authorized room","state":"active","guard_assigned":true,
			"bot_rights":{"manage_chat":true,"delete_messages":false,"restrict_members":true,"invite_users":true,
				"pin_messages":false,"promote_members":false,"change_info":true},"summaries":[]
		}`},
		{"settings", settingsURL, `{"schema_version":1,"specs":[{
			"feature":"guard","title":"Verification","groups":[{"id":"general","title":"General"}],
			"fields":[{"key":"enabled","type":"bool","label":"Enabled","help":"Enable verification.","group":"general","default":true},
				{"key":"mode","type":"enum","label":"Mode","group":"general","default":"strict",
					"options":[{"value":"strict","label":"Strict"}],"visible_if":{"all":[{"field":"enabled","eq":true}]}}],
			"values":{"enabled":true,"mode":"strict"},"etag":"\"0\""
		}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertResponse(t, f.get(t, test.path, authorization, "en"), http.StatusOK, test.response)
		})
	}
}

func TestDetailReauthorizesAfterSummary(t *testing.T) {
	for _, test := range []struct {
		name, code, message string
		owner               int64
		state               chats.ChatState
		missing             bool
	}{
		{"missing snapshot", "forbidden", "Access denied.", 0, "", true},
		{"owner erased", "forbidden", "Access denied.", 0, chats.Active, false},
		{"replaced owner", "forbidden", "Access denied.", otherUserID, chats.Active, false},
		{"removed chat", "forbidden", "Access denied.", ownerID, chats.Removed, false},
		{"bot lost administrator status", "bot_not_admin", "The bot must be a chat administrator.", ownerID, chats.Onboarding, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			collected := false
			f := newReadFixture(t, func(d *Deps) {
				view := d.Chats.(fixtureChats)
				d.Summarizers = []contract.Summarizer{summarizeFunc(func(context.Context, int64, string) (contract.Summary, bool) {
					if test.missing {
						view[0] = chats.ChatSnapshot{}
					} else {
						view[0].OwnerID = test.owner
						view[0].State = test.state
					}
					collected = true
					return contract.Summary{Feature: "guard", Title: "Verification", Lines: []string{"Enabled"}}, true
				})}
			})
			response := f.get(t, detailPath, signedAuthorization(ownerID, "en", f.now), "en")
			if !collected {
				t.Fatal("summary was not reached after authorization")
			}
			assertResponse(t, response, http.StatusForbidden, errorJSON(test.code, test.message))
			f.assertBusinessLogs(t, "authorization denied")
			for _, name := range []string{
				fmt.Sprintf(`yabot_authz_decisions_total{op="view",outcome=%q}`, test.code),
				fmt.Sprintf(`yabot_console_errors_total{code=%q,level="info"}`, test.code),
			} {
				if got := f.metrics.GetOrCreateCounter(name).Get(); got != 1 {
					t.Errorf("%s = %d, want 1", name, got)
				}
			}
		})
	}
}

func TestOnlyAuthorizedDetailRefreshesView(t *testing.T) {
	for _, test := range []struct {
		name, path string
		user       int64
		revoke     bool
		status     int
		want       []int64
	}{
		{"owner opens details", detailPath, ownerID, false, http.StatusOK, []int64{-1001234567890}},
		{"owner reads settings", settingsURL, ownerID, false, http.StatusOK, nil},
		{"non-owner opens details", detailPath, otherUserID, false, http.StatusForbidden, nil},
		{"owner opens onboarding chat", "/api/v1/chats/-7", ownerID, false, http.StatusForbidden, nil},
		{"access lost while reading", detailPath, ownerID, true, http.StatusForbidden, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var view *viewedChats
			f := newReadFixture(t, func(d *Deps) {
				view = &viewedChats{fixtureChats: d.Chats.(fixtureChats)}
				d.Chats = view
				if test.revoke {
					d.Summarizers = []contract.Summarizer{summarizeFunc(func(context.Context, int64, string) (contract.Summary, bool) {
						view.fixtureChats[0].OwnerID = otherUserID
						return contract.Summary{}, false
					})}
				}
			})
			if got := f.get(t, test.path, signedAuthorization(test.user, "en", f.now), "en").Code; got != test.status {
				t.Fatalf("status = %d, want %d", got, test.status)
			}
			if !slices.Equal(view.viewed, test.want) {
				t.Fatalf("refreshed views = %v, want %v", view.viewed, test.want)
			}
		})
	}
}

func TestDetailReturnsSnapshotAfterRefresh(t *testing.T) {
	for _, test := range []struct {
		name     string
		probe    func(*chats.ChatSnapshot)
		status   int
		assigned bool
	}{
		{"guard unassigned", func(chat *chats.ChatSnapshot) { chat.GuardAssigned = false }, http.StatusOK, false},
		{"guard reassigned", func(chat *chats.ChatSnapshot) { chat.GuardAssigned = true }, http.StatusOK, true},
		{"owner replaced", func(chat *chats.ChatSnapshot) { chat.OwnerID = otherUserID }, http.StatusForbidden, false},
		{"chat removed", func(chat *chats.ChatSnapshot) { chat.State = chats.Removed }, http.StatusForbidden, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) {
				view := &viewedChats{fixtureChats: d.Chats.(fixtureChats), probe: test.probe}
				view.fixtureChats[0].GuardAssigned = !test.assigned
				d.Chats = view
			})
			response := f.get(t, detailPath, signedAuthorization(ownerID, "en", f.now), "en")
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
			if test.status != http.StatusOK {
				if strings.Contains(response.Body.String(), "guard_assigned") {
					t.Fatalf("denied response leaked the chat: %s", response.Body)
				}
				return
			}
			var body struct {
				GuardAssigned bool `json:"guard_assigned"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.GuardAssigned != test.assigned {
				t.Fatalf("guard_assigned = %t, want %t", body.GuardAssigned, test.assigned)
			}
		})
	}
}

func TestDetailUsesFinalAuthorizationSnapshot(t *testing.T) {
	for _, test := range []struct {
		name  string
		state chats.ChatState
	}{
		{"snapshot refreshed during authorization", chats.Active},
		{"bot regains administrator status during authorization", chats.Onboarding},
		{"snapshot reappears during authorization", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			summarized := false
			f := newReadFixture(t, func(d *Deps) {
				view := d.Chats.(fixtureChats)
				refreshed := view[0]
				refreshed.Title = "Renamed room"
				refreshed.BotRights = chats.InviteUsers | chats.DeleteMessages
				d.Summarizers = []contract.Summarizer{summarizeFunc(func(context.Context, int64, string) (contract.Summary, bool) {
					view[0].State = test.state
					if test.state == "" {
						view[0] = chats.ChatSnapshot{}
					}
					summarized = true
					return contract.Summary{}, false
				})}
				d.Authz = stagedViews{
					Authz: d.Authz.(*authz.Authz),
					beforeAuthorize: func() {
						if summarized {
							view[0] = refreshed
						}
					},
					afterAuthorize: func() {
						if summarized {
							view[0] = chats.ChatSnapshot{}
						}
					},
				}
			})
			response := f.get(t, detailPath, signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, http.StatusOK, `{
				"id":-1001234567890,"title":"Renamed room","state":"active","guard_assigned":true,
				"bot_rights":{"manage_chat":false,"delete_messages":true,"restrict_members":false,"invite_users":true,
					"pin_messages":false,"promote_members":false,"change_info":false},
				"summaries":[]
			}`)
		})
	}
}

func TestSettingsSnapshotChangesDuringRender(t *testing.T) {
	for _, test := range []struct {
		name, code, message string
		owner               int64
		state               chats.ChatState
	}{
		{"replaced owner", "forbidden", "Access denied.", otherUserID, chats.Active},
		{"removed chat", "forbidden", "Access denied.", ownerID, chats.Removed},
		{"bot lost administrator status", "bot_not_admin", "The bot must be a chat administrator.", ownerID, chats.Onboarding},
		{"replaced owner and bot lost administrator status", "forbidden", "Access denied.", otherUserID, chats.Onboarding},
	} {
		t.Run(test.name, func(t *testing.T) {
			rendered := false
			f := newReadFixture(t, func(d *Deps) {
				view := d.Chats.(fixtureChats)
				registry := d.Settings.(*settings.Registry)
				d.Settings = renderOverride{registry, func(id int64, lang string) settings.Schema {
					i := slices.IndexFunc(view, func(chat chats.ChatSnapshot) bool { return chat.ChatID == id })
					if i < 0 {
						t.Fatalf("no snapshot for chat %d", id)
					}
					view[i].OwnerID = test.owner
					view[i].State = test.state
					schema := registry.Render(id, lang)
					schema.Specs[0].Values["enabled"] = json.RawMessage(`false`)
					rendered = true
					return schema
				}}
			})
			response := f.get(t, settingsURL, signedAuthorization(ownerID, "en", f.now), "en")
			if !rendered {
				t.Fatal("render was not reached after authorization")
			}
			assertResponse(t, response, 403, errorJSON(test.code, test.message))
			f.assertBusinessLogs(t, "authorization denied")
		})
	}
}

func TestReadAuthorizationRejectionObservability(t *testing.T) {
	for _, test := range []struct {
		name, path, code, message string
		userID                    int64
		status                    int
		configure                 func(*Deps)
		logs                      []string
	}{
		{
			name: "non-owner", path: detailPath, userID: otherUserID, status: 403,
			code: "forbidden", message: "Access denied.", logs: []string{"authorization denied"},
		},
		{
			name: "bot not administrator", path: "/api/v1/chats/-7/settings", userID: ownerID, status: 403,
			code: "bot_not_admin", message: "The bot must be a chat administrator.", logs: []string{"authorization denied"},
		},
		{
			name: "authorization unavailable", path: settingsURL, userID: ownerID, status: 503,
			code: "busy", message: "The server is busy. Try again later.",
			configure: func(d *Deps) {
				d.Authz = rejectedViews{Authz: d.Authz.(*authz.Authz), err: fmt.Errorf("check owner: %w", authz.ErrUnavailable)}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newReadFixture(t, test.configure)
			response := f.get(t, test.path, signedAuthorization(test.userID, "en", f.now), "en")
			assertResponse(t, response, test.status, errorJSON(test.code, test.message))
			f.assertBusinessLogs(t, test.logs...)
			name := fmt.Sprintf(`yabot_console_errors_total{code=%q,level="info"}`, test.code)
			if got := f.metrics.GetOrCreateCounter(name).Get(); got != 1 {
				t.Errorf("%s = %d, want 1", name, got)
			}
		})
	}
}

func TestBusyResponseAndObservability(t *testing.T) {
	const privateText = "private dependency payload"
	f := newReadFixture(t, func(d *Deps) {
		d.Authz = rejectedViews{Authz: d.Authz.(*authz.Authz), err: &store.OpError{Err: errors.New(privateText)}}
	})
	response := f.get(t, detailPath, signedAuthorization(ownerID, "zh-Hans", f.now), "en")
	assertResponse(t, response, 503, errorJSON("busy", "服务器繁忙，请稍后重试。"))
	const name = `yabot_console_errors_total{code="busy",level="error"}`
	if got := f.metrics.GetOrCreateCounter(name).Get(); got != 1 {
		t.Errorf("%s = %d, want 1", name, got)
	}
	logs := f.logs.String()
	failureLog := f.assertBusinessLogs(t, "console request failed")[0]
	wantFields := map[string]string{"code": `"busy"`, "level": `"ERROR"`, "chat_id": "-1001234567890", "user_id": "42"}
	for field, want := range wantFields {
		if got := string(failureLog[field]); got != want {
			t.Errorf("busy log %s = %q, want %q", field, got, want)
		}
	}
	for _, unexpected := range []string{privateText, testToken, "Main room", "auth_date"} {
		if strings.Contains(logs, unexpected) {
			t.Errorf("logs include %q: %s", unexpected, logs)
		}
	}
}

func TestReadTrafficMakesNoTelegramCalls(t *testing.T) {
	f := newReadFixture(t, nil)
	for _, test := range []struct {
		uid  int64
		want int
	}{{ownerID, 200}, {otherUserID, 403}} {
		authorization := signedAuthorization(test.uid, "en", f.now)
		for i := range 12 {
			path := []string{detailPath, settingsURL}[i%2]
			want := test.want
			if i >= 10 {
				want = 429
			}
			if got := f.get(t, path, authorization, "en").Code; got != want {
				t.Errorf("user %d, request %d: status %d, want %d", test.uid, i, got, want)
			}
		}
	}
	if enqueues, calls := f.enqueues.Load(), f.telegramCalls.Load(); enqueues != 0 || calls != 0 {
		t.Errorf("View enqueued %d Telegram requests and made %d Bot API calls", enqueues, calls)
	}
}

func TestEmptyDetailSummaries(t *testing.T) {
	f := newReadFixture(t, nil)
	authorization := signedAuthorization(ownerID, "en", f.now)
	assertResponse(t, f.get(t, "/api/v1/chats/-8", authorization, "en"), 200, `{
		"id":-8,"title":"News channel","state":"degraded","guard_assigned":false,
		"bot_rights":{"manage_chat":false,"delete_messages":true,"restrict_members":false,"invite_users":false,
			"pin_messages":true,"promote_members":true,"change_info":false},"summaries":[]
	}`)
}

func TestPublicPrivacyUsesRequestLanguage(t *testing.T) {
	data := []string{"settings_audit", "chat_lists", "language_preference"}
	var languages []string
	f := newReadFixture(t, func(d *Deps) {
		d.Data = data
		d.VerifierPrivacy = func(lang string) []VerifierPrivacy {
			languages = append(languages, lang)
			return []VerifierPrivacy{{
				Kind: "example", Name: "Example Verifier", Data: "Browser information",
				PolicyURL: "https://example.test/policy",
			}}
		}
	})
	data[0] = "changed after registration"
	for _, tc := range []struct {
		name, authorization, acceptLanguage, lang string
	}{
		{"anonymous", "", "zh-CN,en;q=0.8", i18n.ZhHans},
		{"valid credentials do not override header", signedAuthorization(ownerID, "zh-Hans", f.now), "en-US,zh-CN;q=0.8", i18n.En},
		{"missing language falls back to English", "", "", i18n.En},
	} {
		t.Run(tc.name, func(t *testing.T) {
			languages = nil
			response := f.get(t, privacyPath, tc.authorization, tc.acceptLanguage)
			assertResponse(t, response, http.StatusOK, `{
				"data":["settings_audit","chat_lists","language_preference"],
				"verifiers":[{"kind":"example","name":"Example Verifier","data":"Browser information","policy_url":"https://example.test/policy"}]
			}`)
			if !slices.Equal(languages, []string{tc.lang}) {
				t.Errorf("verifier languages = %q, want [%q]", languages, tc.lang)
			}
		})
	}
}

func TestPrivacySerializesEmptyArrays(t *testing.T) {
	for _, tc := range []struct {
		name      string
		verifiers func(string) []VerifierPrivacy
	}{
		{"verifiers not configured", nil},
		{"provider returns nil", func(string) []VerifierPrivacy { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) {
				d.Data = nil
				d.VerifierPrivacy = tc.verifiers
			})
			assertResponse(t, f.get(t, privacyPath, "", "en"), http.StatusOK, `{"data":[],"verifiers":[]}`)
		})
	}
}

type consoleFixture struct {
	console       *Console
	miniApp       *api.API
	server        *httpx.Server
	metrics       *metrics.Set
	logs          consoleTestLogs
	now           time.Time
	enqueues      atomic.Int64
	telegramCalls atomic.Int64
}

type consoleTestLogs struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	written chan struct{}
}

func (l *consoleTestLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.buffer.Write(p)
	select {
	case l.written <- struct{}{}:
	default:
	}
	return n, err
}

func (l *consoleTestLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

func (l *consoleTestLogs) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buffer.Reset()
}

func newReadFixture(t *testing.T, configure func(*Deps)) *consoleFixture {
	t.Helper()
	return newConsoleFixture(t, fixtureOptions{}, configure)
}

type fixtureOptions struct {
	settingsStore settings.Store
	transport     transportFunc
}

func newConsoleFixture(t *testing.T, options fixtureOptions, configure func(*Deps)) *consoleFixture {
	t.Helper()
	f := &consoleFixture{
		metrics: metrics.NewSet(), now: time.Unix(1800000000, 0),
		logs: consoleTestLogs{written: make(chan struct{}, 1)},
	}
	clock := func() time.Time { return f.now }
	log := slog.New(slog.NewJSONHandler(&f.logs, nil))
	f.server = httpx.New(httpx.Deps{Metrics: f.metrics, Log: log, Now: clock})
	catalog := i18n.New(i18n.Deps{Metrics: f.metrics, Log: log})
	defaults := config.Default()
	var err error
	f.miniApp, err = api.New(api.Deps{
		Server: f.server, BotToken: testToken, MaxAge: defaults.Security.InitDataMaxAge.Std(),
		UserRPS: defaults.HTTP.UserRPS, UserBurst: defaults.HTTP.UserBurst,
		Catalog: catalog, Metrics: f.metrics, Log: log, Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	view := fixtureChats{
		{ChatID: -1001234567890, Title: "Main room", Type: models.ChatTypeSupergroup, State: chats.Active, OwnerID: ownerID,
			BotRights: chats.ManageChat | chats.InviteUsers | chats.RestrictMembers | chats.ChangeInfo, GuardAssigned: true},
		{ChatID: -8, Title: "News channel", Type: models.ChatTypeChannel, State: chats.Degraded, OwnerID: ownerID,
			BotRights: chats.DeleteMessages | chats.PinMessages | chats.PromoteMembers},
		{ChatID: -7, Title: "A new room", Type: models.ChatTypeGroup, State: chats.Onboarding, OwnerID: ownerID},
	}
	sdk, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		f.telegramCalls.Add(1)
		if options.transport != nil {
			return options.transport(r)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"status":"creator","user":{"id":42},"is_anonymous":false}}`))}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	outbound := enqueueFunc(func(request sender.Request) error {
		f.enqueues.Add(1)
		err := request.Do(context.Background(), sdk)
		request.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
		return nil
	})
	authorizer, err := authz.New(authz.Deps{
		Chats: view, Reporter: unusedReporter{}, Log: log, Metrics: f.metrics, Now: clock, Sender: outbound,
	})
	if err != nil {
		t.Fatal(err)
	}
	gate := erasure.New()
	registry := fixtureSettings(t, catalog, options.settingsStore, gate)
	deps := Deps{
		API: f.miniApp, Authz: authorizer, Chats: view, Settings: registry, Erasure: gate, Lists: struct{ peerLists }{},
		Sender:       outbound,
		Prefs:        testLanguagePreferences{},
		Maintainer:   func(int64) bool { return false },
		UserErasers:  []contract.UserEraser{registry},
		Applications: fixtureApplications{},
		Data:         []string{"guard_history", "settings_audit", "chats_owner"},
		Log:          log, Metrics: f.metrics, Now: clock,
	}
	if configure != nil {
		configure(&deps)
	}
	if f.console, err = New(deps); err != nil {
		t.Fatal(err)
	}
	f.miniApp.Mount(f.console)
	return f
}

func (f *consoleFixture) assertBusinessLogs(t *testing.T, want ...string) []map[string]json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		records, messages := f.businessLogs(t)
		if len(messages) >= len(want) {
			if !slices.Equal(messages, want) {
				t.Fatalf("business logs = %q, want %q", messages, want)
			}
			return records
		}
		select {
		case <-f.logs.written:
		case <-ctx.Done():
			t.Fatalf("business logs = %q, want %q: %v", messages, want, ctx.Err())
		}
	}
}

func (f *consoleFixture) businessLogs(t *testing.T) ([]map[string]json.RawMessage, []string) {
	t.Helper()
	var records []map[string]json.RawMessage
	var messages []string
	for line := range strings.Lines(f.logs.String()) {
		var record map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		var message string
		if err := json.Unmarshal(record["msg"], &message); err != nil {
			t.Fatal(err)
		}
		if message != "HTTP request" {
			records = append(records, record)
			messages = append(messages, message)
		}
	}
	return records, messages
}

func (f *consoleFixture) get(t *testing.T, path, authorization, acceptLanguage string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	req.Header.Set("Accept-Language", acceptLanguage)
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	return w
}

func signedAuthorization(userID int64, lang string, authDate time.Time) string {
	fields := url.Values{
		"auth_date":   {strconv.FormatInt(authDate.Unix(), 10)},
		"start_param": {"c-1001234567890"},
		"user":        {fmt.Sprintf(`{"id":%d,"language_code":%q}`, userID, lang)},
	}
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	secret.Write([]byte(testToken))
	signature := hmac.New(sha256.New, secret.Sum(nil))
	fmt.Fprintf(signature, "auth_date=%s\nstart_param=%s\nuser=%s", fields.Get("auth_date"), fields.Get("start_param"), fields.Get("user"))
	fields.Set("hash", hex.EncodeToString(signature.Sum(nil)))
	return "tma " + fields.Encode()
}

func errorJSON(code, message string) string {
	return fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, message)
}

func assertResponse(t *testing.T, w *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if w.Code != status || w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("response = %d, %q, %s; want %d and JSON", w.Code, w.Header().Get("Content-Type"), w.Body, status)
	}
	decode := func(body string) any {
		if !json.Valid([]byte(body)) {
			t.Fatalf("invalid JSON: %s", body)
		}
		decoder := json.NewDecoder(strings.NewReader(body))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if !reflect.DeepEqual(decode(w.Body.String()), decode(want)) {
		t.Errorf("JSON = %s, want %s", w.Body, want)
	}
}

type fixtureChats []chats.ChatSnapshot

func (view fixtureChats) State(chatID int64) (chats.ChatSnapshot, bool) {
	for _, chat := range view {
		if chat.ChatID == chatID {
			return chat, true
		}
	}
	return chats.ChatSnapshot{}, false
}

func (view fixtureChats) OwnedBy(userID int64) []chats.ChatRef {
	var refs []chats.ChatRef
	for _, chat := range view {
		if chat.OwnerID == userID {
			refs = append(refs, chats.ChatRef{ID: chat.ChatID, Title: chat.Title, Type: chat.Type, State: chat.State, GuardAssigned: chat.GuardAssigned})
		}
	}
	return refs
}

func (fixtureChats) Purge(context.Context, int64, int64, uint64) error { panic("unexpected purge") }

func (fixtureChats) ClaimToken(int64, int64) (chats.ClaimToken, error) {
	panic("unexpected claim token request")
}

func (fixtureChats) SetOwner(context.Context, int64, int64, chats.ClaimToken) error {
	panic("unexpected owner write")
}

func (fixtureChats) RefreshForView(context.Context, int64) {}

type viewedChats struct {
	fixtureChats
	viewed []int64
	probe  func(*chats.ChatSnapshot)
}

func (v *viewedChats) RefreshForView(_ context.Context, chatID int64) {
	v.viewed = append(v.viewed, chatID)
	if v.probe != nil {
		v.probe(&v.fixtureChats[0])
	}
}

type unusedReporter struct{}

func (unusedReporter) ReportOwnerStale(int64) { panic("unexpected owner-stale report") }

func (unusedReporter) ReportMigrated(int64, int64) { panic("unexpected migration report") }

type transportFunc func(*http.Request) (*http.Response, error)

func (fn transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

type enqueueFunc func(sender.Request) error

func (fn enqueueFunc) Enqueue(req sender.Request) error { return fn(req) }

type summarizeFunc func(context.Context, int64, string) (contract.Summary, bool)

func (fn summarizeFunc) Summary(ctx context.Context, id int64, lang string) (contract.Summary, bool) {
	return fn(ctx, id, lang)
}

type rejectedViews struct {
	*authz.Authz
	err error
}

func (r rejectedViews) Authorize(context.Context, int64, int64, string, authz.Op) (authz.Grant, error) {
	return authz.Grant{}, r.err
}

type administratorViews struct {
	*authz.Authz
	chat chats.ChatSnapshot
}

func (a administratorViews) Authorize(ctx context.Context, userID, chatID int64, group string, op authz.Op) (authz.Grant, error) {
	if op == authz.View && userID == otherUserID && chatID == a.chat.ChatID {
		return authz.Grant{Chat: a.chat}, nil
	}
	return a.Authz.Authorize(ctx, userID, chatID, group, op)
}

type stagedViews struct {
	*authz.Authz
	beforeAuthorize func()
	afterAuthorize  func()
}

func (s stagedViews) Authorize(ctx context.Context, userID, chatID int64, group string, op authz.Op) (authz.Grant, error) {
	if s.beforeAuthorize != nil {
		s.beforeAuthorize()
	}
	grant, err := s.Authz.Authorize(ctx, userID, chatID, group, op)
	if s.afterAuthorize != nil {
		s.afterAuthorize()
	}
	return grant, err
}

type renderOnlyStore struct{ settings.Store }

type renderOverride struct {
	*settings.Registry
	render func(int64, string) settings.Schema
}

func (s renderOverride) Render(id int64, lang string) settings.Schema { return s.render(id, lang) }

func fixtureSettings(t *testing.T, catalog *i18n.Catalog, backing settings.Store, gate *erasure.Gate) *settings.Registry {
	t.Helper()
	if err := catalog.Register("guard", fstest.MapFS{
		"en.toml":      {Data: []byte("title='Verification'\ngeneral='General'\nenabled='Enabled'\nhelp='Enable verification.'\nmode='Mode'\nstrict='Strict'\n")},
		"zh-Hans.toml": {Data: []byte("title='验证'\ngeneral='常规'\nenabled='启用'\nhelp='开启验证。'\nmode='模式'\nstrict='严格'\n")},
	}); err != nil {
		t.Fatal(err)
	}
	if backing == nil {
		backing = renderOnlyStore{}
	}
	registry, err := settings.New(settings.Deps{
		Store: backing, Catalog: catalog, Janitor: janitor.New(janitor.Deps{}), AuditRetention: 24 * time.Hour, Erasure: gate,
	})
	if err != nil {
		t.Fatal(err)
	}
	settings.Register[struct {
		Enabled bool   `json:"enabled"`
		Mode    string `json:"mode"`
	}](registry, settings.Spec{
		Feature: "guard", PermGroup: "moderation", Version: 1, Title: "guard.title",
		Groups: []settings.GroupMeta{{ID: "general", Title: "guard.general"}},
		Fields: []settings.Field{
			{Key: "enabled", Type: settings.FieldBool, Label: "guard.enabled", Help: "guard.help", Group: "general", Default: json.RawMessage(`true`)},
			{Key: "mode", Type: settings.FieldEnum, Label: "guard.mode", Group: "general", Default: json.RawMessage(`"strict"`),
				Options:   []settings.Option{{Value: "strict", Label: "guard.strict"}},
				VisibleIf: &settings.Cond{All: []settings.Clause{{Field: "enabled", Eq: json.RawMessage(`true`)}}}},
		},
	})
	registry.Freeze()
	return registry
}
