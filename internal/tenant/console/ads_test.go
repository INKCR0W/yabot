package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/tenant/access"
	"github.com/a0love/yabot/internal/tenant/contract"
	"github.com/a0love/yabot/internal/tenant/peerlist"
)

// fixtureAds has the records of the fixture chat only.
type fixtureAds struct {
	records  []contract.AdRecord
	next     string
	err      error
	queries  *[]contract.AdQuery
	handled  *[]contract.AdAction
	onHandle func(context.Context)
	handler  *int64
}

func (a fixtureAds) HandleAd(ctx context.Context, chatID, id int64, action contract.AdAction, valid func() bool, handler func() int64) (
	contract.AdRecord, string, error) {
	if a.onHandle != nil {
		a.onHandle(ctx)
	}
	if a.handled != nil {
		*a.handled = append(*a.handled, action)
	}
	record, found, _ := a.AdRecord(context.Background(), chatID, id)
	switch {
	case a.err != nil:
		return record, "", a.err
	case !found:
		return record, "", contract.ErrNoAdRecord
	case !valid():
		return record, "", peerlist.ErrStale
	}
	if a.handler != nil {
		*a.handler = handler()
	}
	switch {
	case action == contract.BanAdSender:
		return record, "removed", nil
	}
	return record, "", nil
}

func (a fixtureAds) AdRecords(_ context.Context, chatID int64, query contract.AdQuery) ([]contract.AdRecord, string, error) {
	if a.queries != nil {
		*a.queries = append(*a.queries, query)
	}
	if chatID != fixtureChatID {
		return nil, "", a.err
	}
	return a.records, a.next, a.err
}

func (a fixtureAds) AdRecord(_ context.Context, chatID, id int64) (contract.AdRecord, bool, error) {
	for _, record := range a.records {
		if chatID == fixtureChatID && record.ID == id {
			return record, true, a.err
		}
	}
	return contract.AdRecord{}, false, a.err
}

func (a fixtureAds) AdsFrom(_ context.Context, chatID, userID int64) (records []contract.AdRecord, err error) {
	for _, record := range a.records {
		if chatID == fixtureChatID && record.UserID == userID {
			records = append(records, record)
		}
	}
	return records, a.err
}

func (a fixtureAds) AdsToday(context.Context, int64) (int64, error) {
	return int64(len(a.records)), a.err
}

var sampleAds = []contract.AdRecord{
	{ID: 12, UserID: 5, Name: "Ann Lee", Username: "ann", Content: "sticker", Text: "buy\nthis", SentAt: time.Unix(1_700_000_000, 0),
		Kind: "ad", Part: "name", Source: "review", Message: "deleted", Member: "banned", IsDismissed: true},
	{ID: 11, UserID: 5, Content: "text", Text: "maybe", SentAt: time.Unix(1_699_999_000, 0), Kind: "unsure", Part: "text", Source: "model",
		Message: "kept", Member: "none"},
}

const (
	adsPath     = detailPath + "/ads"
	firstAdJSON = `{"id":12,"user_id":5,"name":"Ann Lee","username":"ann","content":"sticker","text":"buy\nthis","kind":"ad","part":"name","source":"review",
		"message":"deleted","member":"banned","dismissed":true,"sent_at":1700000000000}`
)

func TestAdRoutesNeedTheFeature(t *testing.T) {
	f := newReadFixture(t, nil)
	for _, path := range []string{adsPath, adsPath + "/12"} {
		if response := f.get(t, path, signedAuthorization(ownerID, "en", f.now), "en"); response.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, response.Code)
		}
	}
	if response := f.get(t, detailPath, signedAuthorization(ownerID, "en", f.now), "en"); strings.Contains(response.Body.String(), "ads_today") {
		t.Errorf("chat detail counts ad records without the feature: %s", response.Body)
	}
}

func TestAdRouteAuthorization(t *testing.T) {
	var queries []contract.AdQuery
	f := newReadFixture(t, func(d *Deps) { d.Ads = fixtureAds{records: sampleAds, queries: &queries} })
	for _, suffix := range []string{"/ads", "/ads/12"} {
		for _, tc := range []struct {
			name, chatPath, code, message string
			userID                        int64
			status                        int
		}{
			{"anonymous", detailPath, "unauthorized", "Authentication failed.", 0, http.StatusUnauthorized},
			{"non-owner", detailPath, "forbidden", "Access denied.", otherUserID, http.StatusForbidden},
			{"bot not administrator", "/api/v1/chats/-7", "bot_not_admin", "The bot must be a chat administrator.", ownerID, http.StatusForbidden},
		} {
			t.Run(tc.name+suffix, func(t *testing.T) {
				var authorization string
				if tc.userID != 0 {
					authorization = signedAuthorization(tc.userID, "en", f.now)
				}
				assertResponse(t, f.get(t, tc.chatPath+suffix, authorization, "en"), tc.status, errorJSON(tc.code, tc.message))
			})
		}
	}
	if len(queries) != 0 || f.telegramCalls.Load() != 0 {
		t.Errorf("denied requests read %d lists or called Telegram %d times", len(queries), f.telegramCalls.Load())
	}
}

func TestChatDetailCountsAdRecords(t *testing.T) {
	for _, records := range [][]contract.AdRecord{nil, sampleAds} {
		f := newReadFixture(t, func(d *Deps) { d.Ads = fixtureAds{records: records} })
		response := f.get(t, detailPath, signedAuthorization(ownerID, "en", f.now), "en")
		if want := fmt.Sprintf(`"ads_today":%d,`, len(records)); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
			t.Errorf("chat detail = %d %s, want %s", response.Code, response.Body, want)
		}
	}
}

func TestAdList(t *testing.T) {
	var queries []contract.AdQuery
	f := newReadFixture(t, func(d *Deps) { d.Ads = fixtureAds{records: sampleAds, next: "1699999000.11", queries: &queries} })
	response := f.get(t, adsPath+"?kind=ad&before=1700000999.12&search=%40Ann%26+x", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusOK, `{"entries":[`+firstAdJSON+`,
		{"id":11,"user_id":5,"content":"text","text":"maybe","kind":"unsure","part":"text","source":"model","message":"kept","member":"none","dismissed":false,"sent_at":1699999000000}
	],"next":"1699999000.11","retention_days":7}`)
	if want := (contract.AdQuery{Kind: "ad", Search: "@Ann& x", Before: "1700000999.12", Limit: 50}); len(queries) != 1 || queries[0] != want {
		t.Errorf("queries = %+v, want %+v", queries, want)
	}
	for _, kind := range []string{"", "adult", "unsure"} {
		if response := f.get(t, adsPath+"?kind="+kind, signedAuthorization(ownerID, "en", f.now), "en"); response.Code != http.StatusOK {
			t.Errorf("kind %q = %d, want 200", kind, response.Code)
		}
	}
	if calls := f.enqueues.Load(); calls != 0 {
		t.Errorf("the list sent %d Telegram requests, want none", calls)
	}
}

func TestAdListEmptyPage(t *testing.T) {
	f := newReadFixture(t, func(d *Deps) { d.Ads = fixtureAds{} })
	assertResponse(t, f.get(t, adsPath, signedAuthorization(ownerID, "en", f.now), "en"), http.StatusOK, `{"entries":[],"next":"","retention_days":7}`)
}

func TestAdErrors(t *testing.T) {
	const privateText = "private database error"
	badRequest, busy := errorJSON("bad_request", "Invalid request."), errorJSON("busy", "The server is busy. Try again later.")
	for _, tc := range []struct {
		name, path, level string
		err               error
		status            int
		body              string
	}{
		{"invalid cursor", "?before=x", "INFO", contract.ErrInvalidCursor, http.StatusBadRequest, badRequest},
		{"unknown kind", "?kind=normal", "INFO", nil, http.StatusBadRequest, badRequest},
		{"long search", "?search=" + strings.Repeat("a", 130), "INFO", nil, http.StatusBadRequest, badRequest},
		{"invalid query", "?before=%zz", "INFO", nil, http.StatusBadRequest, badRequest},
		{"busy list", "", "INFO", store.ErrBusy, http.StatusServiceUnavailable, busy},
		{"unexpected list", "", "ERROR", errors.New(privateText), http.StatusServiceUnavailable, busy},
		{"unexpected detail", "/12", "ERROR", errors.New(privateText), http.StatusServiceUnavailable, busy},
		{"no such record", "/13", "INFO", nil, http.StatusNotFound, errorJSON("not_found", "Not found.")},
		{"invalid ID", "/x", "INFO", nil, http.StatusBadRequest, badRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) { d.Ads = fixtureAds{records: sampleAds, err: tc.err} })
			assertResponse(t, f.get(t, adsPath+tc.path, signedAuthorization(ownerID, "en", f.now), "en"), tc.status, tc.body)
			record := f.assertBusinessLogs(t, "console request failed")[0]
			if got := string(record["level"]); got != strconv.Quote(tc.level) {
				t.Errorf("log level = %s, want %s", got, tc.level)
			}
			if strings.Contains(f.logs.String(), privateText) || f.enqueues.Load() != 0 {
				t.Errorf("log contains private error text, or %d Telegram requests were sent", f.enqueues.Load())
			}
		})
	}
}

func TestAdDetail(t *testing.T) {
	lists := startConsoleLists(t, openConsoleTestStore(t, peerlist.Migrations()), nil)
	if err := lists.Add(t.Context(), peerlist.Blacklist, fixtureChatID, 5, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	f := newConsoleFixture(t, fixtureOptions{transport: applicantTransport(t, applicantMember, memberReply{http.StatusBadRequest,
		`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`})}, func(d *Deps) {
		d.Ads = fixtureAds{records: sampleAds}
		d.Lists = lists
	})
	response := f.get(t, adsPath+"/12", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusOK, `{"record":`+firstAdJSON+`,"handler":null,"others":[{"id":11,"user_id":5,"content":"text","text":"maybe",
		"kind":"unsure","part":"text","source":"model","message":"kept","member":"none","dismissed":false,"sent_at":1699999000000}],
		"blacklisted":true,"profile":{
		"first_name":"Ann","last_name":"Lee","usernames":["ann"],"is_premium":true,"language":"zh-hans","status":"restricted","until":1800003600000}}`)
	if logs := f.logs.String(); strings.Contains(logs, "Ann") || strings.Contains(logs, "buy") {
		t.Errorf("logs contain the record or the profile: %s", logs)
	}
}

func TestAdDetailNamesTheHandler(t *testing.T) {
	user := func(id string) memberReply {
		return memberReply{http.StatusOK, `{"ok":true,"result":{"status":"member","user":{"id":` + id + `,"first_name":"Kit","last_name":"Lane"}}}`}
	}
	for _, tc := range []struct {
		name  string
		by    int64
		reply memberReply
		want  string
		moved [][2]int64
	}{
		{"found", 77, user("77"), `{"id":77,"name":"Kit Lane"}`, nil},
		{"not found", 77, memberReply{http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: user not found"}`}, `{"id":77}`, nil},
		{"group upgraded", 77, memberReply{http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat",
			"parameters":{"migrate_to_chat_id":-10055}}`}, `{"id":77}`, [][2]int64{{fixtureChatID, -10055}}},
		{"nobody", 0, memberReply{}, `null`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := applicantTransport(t, user("5"), memberReply{http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`})
			var log *migrationLog
			f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
				if err := r.ParseMultipartForm(1024); err != nil {
					return nil, err
				}
				if r.FormValue("user_id") != "77" {
					return sender(r)
				}
				if method, chatID := path.Base(r.URL.Path), r.FormValue("chat_id"); method != "getChatMember" || chatID != fmt.Sprint(fixtureChatID) {
					t.Errorf("%s in chat %s, want getChatMember in %d", method, chatID, fixtureChatID)
				}
				response := telegramTestResponse(tc.reply.body)
				response.StatusCode = tc.reply.status
				return response, nil
			}}, func(d *Deps) {
				record := sampleAds[0]
				record.HandledBy = tc.by
				d.Ads = fixtureAds{records: []contract.AdRecord{record}}
				log = &migrationLog{fixtureChats: d.Chats.(fixtureChats)}
				d.Chats = log
			})
			response := f.get(t, adsPath+"/12", signedAuthorization(ownerID, "en", f.now), "en")
			if body := response.Body.String(); !strings.Contains(body, `"handler":`+tc.want+`,"others":[]`) {
				t.Errorf("detail = %s, want handler %s and no other records", body, tc.want)
			}
			if !slices.Equal(log.reports, tc.moved) {
				t.Errorf("reported upgrades = %v, want %v", log.reports, tc.moved)
			}
		})
	}
}

func TestHandlerOfAnAd(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       string
		erasedDuring string
		want         int64
	}{
		{"administrator", statusBanning, "", managerID},
		{"anonymous administrator", statusBanning + `,"is_anonymous":true`, "", managerID},
		{"data deleted during authorization", statusBanning, "authorization", 0},
		{"data deleted during the action", statusBanning, "action", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			granted := &grantedAccess{basis: access.Admin}
			f, _ := newManagerFixture(t, granted, &tc.status)
			erase := sync.OnceFunc(func() { f.console.deps.Erasure.Begin(managerID)() })
			if tc.erasedDuring == "authorization" {
				granted.onBasis = erase
			}
			handler := int64(-1)
			f.console.deps.Ads = fixtureAds{records: sampleAds, handler: &handler, onHandle: func(context.Context) {
				if tc.erasedDuring == "action" {
					erase()
				}
			}}
			response := f.write(t, http.MethodPost, adsPath+"/12/delete", "", "", signedAuthorization(managerID, "en", f.now))
			if response.Code != http.StatusOK || handler != tc.want {
				t.Errorf("status %d, handler %d, want %d", response.Code, handler, tc.want)
			}
		})
	}
}

func TestHandleAd(t *testing.T) {
	for action, outcome := range map[contract.AdAction]string{contract.DeleteAd: "", contract.BanAdSender: `,"outcome":"removed"`, contract.DismissAd: ""} {
		t.Run(string(action), func(t *testing.T) {
			var handled []contract.AdAction
			f := newReadFixture(t, func(d *Deps) { d.Ads = fixtureAds{records: sampleAds, handled: &handled} })
			path := adsPath + "/12/" + string(action)
			for user, code := range map[int64]int{0: http.StatusUnauthorized, otherUserID: http.StatusForbidden} {
				authorization := ""
				if user != 0 {
					authorization = signedAuthorization(user, "en", f.now)
				}
				if got := f.write(t, http.MethodPost, path, "", "", authorization).Code; got != code {
					t.Errorf("status for user %d = %d, want %d", user, got, code)
				}
			}
			if len(handled) != 0 {
				t.Fatalf("handled %q for people without access", handled)
			}
			response := f.write(t, http.MethodPost, path, "", "", signedAuthorization(ownerID, "en", f.now))
			assertResponse(t, response, http.StatusOK, `{"record":`+firstAdJSON+outcome+`}`)
			if n := f.telegramCalls.Load(); n != 1 {
				t.Errorf("ownership confirmed %d times, want once", n)
			}
			if len(handled) != 1 || handled[0] != action {
				t.Errorf("handled = %q, want %q", handled, action)
			}
		})
	}
}

func TestHandleAdStopsWhenTheChatChangesHands(t *testing.T) {
	var view fixtureChats
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			return nil, err
		}
		for i := range view {
			view[i].OwnerID = otherUserID
		}
		return claimMemberResponse(r, "creator")
	}}, func(d *Deps) {
		d.Ads = fixtureAds{records: sampleAds}
		view = d.Chats.(fixtureChats)
	})
	response := f.write(t, http.MethodPost, adsPath+"/12/dismiss", "", "", signedAuthorization(ownerID, "en", f.now))
	assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
}

func TestHandleAdContinuesAfterThePageCloses(t *testing.T) {
	ctx, leave := context.WithCancel(t.Context())
	f := newReadFixture(t, func(d *Deps) {
		d.Ads = fixtureAds{records: sampleAds, onHandle: func(handling context.Context) {
			leave()
			if err := handling.Err(); err != nil {
				t.Errorf("handling stopped with the request: %v", err)
			}
			if _, ok := handling.Deadline(); !ok {
				t.Error("handling has no time limit")
			}
		}}
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, adsPath+"/12/ban", nil)
	r.Header.Set("Authorization", signedAuthorization(ownerID, "en", f.now))
	f.server.Handler().ServeHTTP(httptest.NewRecorder(), r)
	if ctx.Err() == nil {
		t.Error("nothing was handled")
	}
}

func TestHandleAdErrors(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		err      error
		status   int
		code     string
	}{
		{"no such record", "13", nil, http.StatusNotFound, "not_found"},
		{"invalid ID", "x", nil, http.StatusBadRequest, "bad_request"},
		{"too old", "12", contract.ErrAdTooOld, http.StatusConflict, "conflict"},
		{"blacklist is full", "12", peerlist.ErrFull, http.StatusConflict, "limit_reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) { d.Ads = fixtureAds{records: sampleAds, err: tc.err} })
			response := f.write(t, http.MethodPost, adsPath+"/"+tc.id+"/ban", "", "", signedAuthorization(ownerID, "en", f.now))
			if response.Code != tc.status || !strings.Contains(response.Body.String(), `"`+tc.code+`"`) {
				t.Errorf("response = %d %s, want %d %s", response.Code, response.Body, tc.status, tc.code)
			}
		})
	}
}
