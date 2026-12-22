package console

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const namesPath = detailPath + "/names?ids="

// localPeers lists 1 on the blacklist and 3 on the command allowlist of the fixture chat, and 7 on another
// chat's blacklist.
func localPeers(t *testing.T) *peerlist.Lists {
	t.Helper()
	lists := startConsoleLists(t, openConsoleTestStore(t, peerlist.Migrations()), nil)
	for _, entry := range []struct {
		kind         peerlist.Kind
		chatID, peer int64
	}{
		{peerlist.Blacklist, fixtureChatID, 1},
		{peerlist.Operators, fixtureChatID, 3},
		{peerlist.Blacklist, -8, 7},
	} {
		if err := lists.Add(t.Context(), entry.kind, entry.chatID, entry.peer, nil); err != nil {
			t.Fatal(err)
		}
	}
	return lists
}

// applicantLog records Applicants calls and reports the IDs in applied as applicants of the fixture chat.
type applicantLog struct {
	fixtureApplications
	mu      sync.Mutex
	asked   [][]int64
	applied []int64
	err     error
}

func (l *applicantLog) Applicants(_ context.Context, chatID int64, userIDs []int64) ([]int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, slices.Clone(userIDs))
	if l.err != nil {
		return nil, l.err
	}
	var found []int64
	for _, id := range userIDs {
		if chatID == fixtureChatID && slices.Contains(l.applied, id) {
			found = append(found, id)
		}
	}
	return found, nil
}

func TestChatNamesLookUpOnlyLocalPeers(t *testing.T) {
	applicants := &applicantLog{applied: []int64{2}}
	var classes []sender.Class
	f := newConsoleFixture(t, fixtureOptions{transport: memberNameTransport(t, map[string]memberReply{
		"1": annMember, "2": leftMember, "3": missingMember,
	})}, func(d *Deps) {
		d.Lists = localPeers(t)
		d.Applications = applicants
		outbound := d.Sender
		d.Sender = enqueueFunc(func(req sender.Request) error {
			classes = append(classes, req.Class)
			if !req.NoRetry {
				t.Errorf("name lookup %s allows retries", req.Method)
			}
			return outbound.Enqueue(req)
		})
	})
	response := f.get(t, namesPath+"4,1,7,2,3", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusOK, `{"names":[
		{"id":4,"name":"","username":""},
		{"id":1,"name":"Ann Lee","username":"ann"},
		{"id":7,"name":"","username":""},
		{"id":2,"name":"Bo","username":""},
		{"id":3,"name":"","username":""}
	]}`)
	if calls := f.telegramCalls.Load(); calls != 3 {
		t.Errorf("Telegram calls = %d, want one per listed peer or applicant and none for 4 and 7", calls)
	}
	if want := []sender.Class{sender.Background, sender.Background, sender.Background}; !slices.Equal(classes, want) {
		t.Errorf("lookup classes = %v, want %v", classes, want)
	}
	if want := [][]int64{{4, 7, 2}}; !slices.EqualFunc(applicants.asked, want, slices.Equal) {
		t.Errorf("Applicants asked for %v, want only the unlisted IDs %v", applicants.asked, want)
	}
	if logs := f.logs.String(); strings.Contains(logs, "Ann") || strings.Contains(logs, "ann") {
		t.Errorf("logs contain a looked-up name: %s", logs)
	}
}

func TestChatNamesSkipApplicationLogWhenAllAreListed(t *testing.T) {
	applicants := &applicantLog{}
	f := newConsoleFixture(t, fixtureOptions{transport: memberNameTransport(t, map[string]memberReply{
		"1": annMember, "3": leftMember,
	})}, func(d *Deps) {
		d.Lists = localPeers(t)
		d.Applications = applicants
	})
	response := f.get(t, namesPath+"3,1", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusOK,
		`{"names":[{"id":3,"name":"Bo","username":""},{"id":1,"name":"Ann Lee","username":"ann"}]}`)
	if len(applicants.asked) != 0 || f.telegramCalls.Load() != 2 {
		t.Errorf("Applicants calls %v, Telegram calls %d, want none and 2", applicants.asked, f.telegramCalls.Load())
	}
}

func TestChatNamesRouteAuthorization(t *testing.T) {
	applicants := &applicantLog{applied: []int64{2}}
	f := newReadFixture(t, func(d *Deps) {
		d.Lists = localPeers(t)
		d.Applications = applicants
	})
	for _, tc := range []struct {
		name, chatPath, code, message string
		userID                        int64
		status                        int
	}{
		{"anonymous", detailPath, "unauthorized", "Authentication failed.", 0, http.StatusUnauthorized},
		{"non-owner", detailPath, "forbidden", "Access denied.", otherUserID, http.StatusForbidden},
		{"owner of another chat", "/api/v1/chats/-9", "forbidden", "Access denied.", ownerID, http.StatusForbidden},
		{"bot not administrator", "/api/v1/chats/-7", "bot_not_admin", "The bot must be a chat administrator.", ownerID, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var authorization string
			if tc.userID != 0 {
				authorization = signedAuthorization(tc.userID, "en", f.now)
			}
			assertResponse(t, f.get(t, tc.chatPath+"/names?ids=1,2,3", authorization, "en"), tc.status, errorJSON(tc.code, tc.message))
		})
	}
	if len(applicants.asked) != 0 || f.telegramCalls.Load() != 0 {
		t.Errorf("denied requests read applicants %v or called Telegram %d times", applicants.asked, f.telegramCalls.Load())
	}
}

func TestChatNamesRechecksOwnershipAfterLookup(t *testing.T) {
	var view fixtureChats
	answer := memberNameTransport(t, map[string]memberReply{"1": annMember})
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		view[0].OwnerID = otherUserID
		return answer(r)
	}}, func(d *Deps) {
		view = d.Chats.(fixtureChats)
		d.Lists = localPeers(t)
	})
	response := f.get(t, namesPath+"1", signedAuthorization(ownerID, "en", f.now), "en")
	assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
}

func TestChatNamesRejectInvalidIDs(t *testing.T) {
	applicants := &applicantLog{applied: []int64{2}}
	f := newReadFixture(t, func(d *Deps) {
		d.Lists = localPeers(t)
		d.Applications = applicants
	})
	owner := signedAuthorization(ownerID, "en", f.now)
	tooMany := make([]string, peerlist.MaxNameIDs+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i + 10)
	}
	for _, query := range []string{
		"/names", "/names?ids=", "/names?ids=a", "/names?ids=0", "/names?ids=-1", "/names?ids=1.5", "/names?ids=4503599627370496",
		"/names?ids=1,1", "/names?ids=1,", "/names?ids=,1", "/names?ids=1;2", "/names?ids=1&ids=2", "/names?ids=%zz",
		"/names?ids=" + strings.Join(tooMany, ","),
	} {
		t.Run(query, func(t *testing.T) {
			f.now = f.now.Add(time.Second) // stay under the per-user request limit
			assertResponse(t, f.get(t, detailPath+query, owner, "en"), http.StatusBadRequest, errorJSON("bad_request", "Invalid request."))
		})
	}
	if len(applicants.asked) != 0 || f.telegramCalls.Load() != 0 {
		t.Errorf("invalid requests read applicants %v or called Telegram %d times", applicants.asked, f.telegramCalls.Load())
	}
	assertResponse(t, f.get(t, detailPath+"/names?ids="+strings.Join(tooMany[1:], ","), owner, "en"), http.StatusOK,
		`{"names":[`+namesJSON(tooMany[1:])+`]}`)
}

func namesJSON(ids []string) string {
	entries := make([]string, len(ids))
	for i, id := range ids {
		entries[i] = `{"id":` + id + `,"name":"","username":""}`
	}
	return strings.Join(entries, ",")
}

func TestChatNamesApplicationLogFailure(t *testing.T) {
	const privateText = "private database error"
	for _, tc := range []struct {
		name, level string
		err         error
	}{
		{"busy", "INFO", store.ErrBusy},
		{"unexpected", "ERROR", errors.New(privateText)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) {
				d.Lists = localPeers(t)
				d.Applications = &applicantLog{err: tc.err}
			})
			response := f.get(t, namesPath+"1,2", signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
			record := f.assertBusinessLogs(t, "console request failed")[0]
			if got := string(record["level"]); got != strconv.Quote(tc.level) {
				t.Errorf("log level = %s, want %s", got, tc.level)
			}
			if strings.Contains(f.logs.String(), privateText) || f.telegramCalls.Load() != 0 {
				t.Errorf("failure logged private text or called Telegram %d times", f.telegramCalls.Load())
			}
		})
	}
}

// blacklisted holds the fixture chat's blacklist without a store.
type blacklisted []int64

func (blacklisted) Count(peerlist.Kind, int64) int { return 0 }

func (b blacklisted) Listed(kind peerlist.Kind, chatID, peerID int64) bool {
	return kind == peerlist.Blacklist && chatID == fixtureChatID && slices.Contains(b, peerID)
}

func (blacklisted) Page(context.Context, peerlist.Kind, int64, int64) ([]peerlist.Entry, int64, bool, error) {
	panic("unexpected list page")
}

func (blacklisted) Add(context.Context, peerlist.Kind, int64, int64, func() bool) error {
	panic("unexpected list write")
}

func (blacklisted) Remove(context.Context, peerlist.Kind, int64, int64, func() bool) (bool, error) {
	panic("unexpected list write")
}

func TestChatNameLookupsShareOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := make(chan sender.Request, 1)
		started := time.Now()
		f := newConsoleFixture(t, fixtureOptions{transport: memberNameTransport(t, map[string]memberReply{"1": annMember, "3": annMember})},
			func(d *Deps) {
				d.Lists = blacklisted{1, 3}
				outbound := d.Sender
				d.Sender = enqueueFunc(func(req sender.Request) error {
					if req.Class != sender.Background || !req.NoRetry || !req.Deadline.Equal(started.Add(5*time.Second)) {
						t.Errorf("lookup request = %s NoRetry=%t deadline %s", req.Class, req.NoRetry, req.Deadline)
					}
					select {
					case hung <- req:
						return nil
					default:
						return outbound.Enqueue(req)
					}
				})
			})
		response := f.get(t, namesPath+"1,3", signedAuthorization(ownerID, "en", f.now), "en")
		if elapsed := time.Since(started); elapsed != 5*time.Second {
			t.Errorf("names returned after %s, want the 5s lookup deadline", elapsed)
		}
		if response.Code != http.StatusOK || strings.Count(response.Body.String(), `"name":""`) != 1 {
			t.Errorf("response = %d %s, want one name and one empty entry", response.Code, response.Body)
		}
		(<-hung).Done(sender.Result{})
	})
}

type migrationLog struct {
	fixtureChats
	reports [][2]int64
}

func (l *migrationLog) ReportMigrated(oldID, newID int64) {
	l.reports = append(l.reports, [2]int64{oldID, newID})
}

func TestNameLookupsReportMigration(t *testing.T) {
	migrated := memberReply{http.StatusBadRequest, `{"ok":false,"error_code":400,` +
		`"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-10055}}`}
	for _, tc := range []struct {
		name, path string
		first      memberReply
	}{
		{"every lookup", namesPath + "1,3", migrated},
		{"one lookup", namesPath + "1,3", annMember},
		{"preview", detailPath + "/peers/1", migrated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log *migrationLog
			f := newConsoleFixture(t, fixtureOptions{
				transport: memberNameTransport(t, map[string]memberReply{"1": tc.first, "3": migrated}),
			}, func(d *Deps) {
				log = &migrationLog{fixtureChats: d.Chats.(fixtureChats)}
				d.Chats = log
				d.Lists = localPeers(t)
			})
			f.get(t, tc.path, signedAuthorization(ownerID, "en", f.now), "en")
			if want := [][2]int64{{fixtureChatID, -10055}}; !slices.Equal(log.reports, want) {
				t.Errorf("migration reports = %v, want %v", log.reports, want)
			}
		})
	}
}
