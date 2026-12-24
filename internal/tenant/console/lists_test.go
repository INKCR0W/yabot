package console

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

func TestChatListRouteAuthorization(t *testing.T) {
	for _, list := range []string{"blacklist", "operators"} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			t.Run(list+"/"+method, func(t *testing.T) {
				f := newReadFixture(t, nil)
				for _, tc := range []struct {
					name, chatPath, code, message string
					userID                        int64
					status                        int
				}{
					{"anonymous", detailPath, "unauthorized", "Authentication failed.", 0, http.StatusUnauthorized},
					{"non-owner", detailPath, "forbidden", "Access denied.", otherUserID, http.StatusForbidden},
					{"non-owner of onboarding chat", "/api/v1/chats/-7", "forbidden", "Access denied.", otherUserID, http.StatusForbidden},
					{"bot not administrator", "/api/v1/chats/-7", "bot_not_admin", "The bot must be a chat administrator.", ownerID, http.StatusForbidden},
				} {
					t.Run(tc.name, func(t *testing.T) {
						path := tc.chatPath + "/" + list
						if method != http.MethodGet {
							path += "/123"
						}
						var authorization string
						if tc.userID != 0 {
							authorization = signedAuthorization(tc.userID, "en", f.now)
						}
						response := f.write(t, method, path, "", "", authorization)
						assertResponse(t, response, tc.status, errorJSON(tc.code, tc.message))
					})
				}
				if calls := f.telegramCalls.Load(); calls != 0 {
					t.Errorf("denied requests triggered %d Telegram calls", calls)
				}
			})
		}
	}
}

func TestChatListParameters(t *testing.T) {
	for _, list := range []string{"blacklist", "operators"} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			t.Run(list+"/"+method, func(t *testing.T) {
				f := newReadFixture(t, nil)
				path := detailPath + "/" + list
				badChatPath := "/api/v1/chats/not-an-integer/" + list
				var paths []string
				if method == http.MethodGet {
					paths = []string{badChatPath}
					for _, query := range []string{"", "text", "0", "-1", "1.5", "9223372036854775808", "%zz", "%", "1;"} {
						paths = append(paths, path+"?after="+query)
					}
				} else {
					paths = []string{badChatPath + "/123"}
					for _, id := range []string{"text", "0", "-1", "1.5", "4503599627370496", "9223372036854775808"} {
						paths = append(paths, path+"/"+id)
					}
				}
				authorization := signedAuthorization(ownerID, "en", f.now)
				for _, invalid := range paths {
					t.Run(invalid, func(t *testing.T) {
						response := f.write(t, method, invalid, "", "", authorization)
						assertResponse(t, response, http.StatusBadRequest, errorJSON("bad_request", "Invalid request."))
					})
				}
				if calls := f.telegramCalls.Load(); calls != 0 {
					t.Errorf("invalid requests triggered %d Telegram calls", calls)
				}
			})
		}
	}
}

func TestChatListViewRechecksOwnershipAfterReading(t *testing.T) {
	for _, list := range []string{"blacklist", "operators"} {
		t.Run(list, func(t *testing.T) {
			read := false
			f := newReadFixture(t, func(d *Deps) {
				view := d.Chats.(fixtureChats)
				d.Lists = listPageOverride{page: func(context.Context, peerlist.Kind, int64, int64) ([]peerlist.Entry, int64, bool, error) {
					read = true
					view[0].OwnerID = otherUserID
					return []peerlist.Entry{{PeerID: 7, AddedAt: time.Unix(123, 0)}}, 7, false, nil
				}}
			})
			response := f.get(t, detailPath+"/"+list, signedAuthorization(ownerID, "en", f.now), "en")
			if !read {
				t.Fatal("request did not reach the list read")
			}
			assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
		})
	}
}

func TestChatListReadFailure(t *testing.T) {
	const privateText = "private database error"
	for _, tc := range []struct {
		name, level string
		err         error
	}{
		{"busy", "INFO", store.ErrBusy},
		{"canceled", "INFO", context.Canceled},
		{"unexpected", "ERROR", errors.New(privateText)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReadFixture(t, func(d *Deps) {
				d.Lists = listPageOverride{page: func(context.Context, peerlist.Kind, int64, int64) ([]peerlist.Entry, int64, bool, error) {
					return nil, 0, false, tc.err
				}}
			})
			response := f.get(t, detailPath+"/blacklist", signedAuthorization(ownerID, "en", f.now), "en")
			assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
			record := f.assertBusinessLogs(t, "console request failed")[0]
			if got := string(record["level"]); got != strconv.Quote(tc.level) {
				t.Errorf("list read failure log level = %s, want %s", got, tc.level)
			}
			if strings.Contains(f.logs.String(), privateText) {
				t.Error("list read failure log contains private error text")
			}
		})
	}
}

func TestChatListViewDoesNotRequireLiveOwnershipCheck(t *testing.T) {
	f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("Telegram transport unavailable")
	}}, func(d *Deps) {
		d.Lists = listPageOverride{page: func(context.Context, peerlist.Kind, int64, int64) ([]peerlist.Entry, int64, bool, error) {
			return nil, 0, false, nil
		}}
	})
	authorization := signedAuthorization(ownerID, "en", f.now)
	for _, list := range []string{"blacklist", "operators"} {
		path := detailPath + "/" + list
		assertResponse(t, f.get(t, path, authorization, "en"), http.StatusOK, `{"entries":[],"next":null,"total":0}`)
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			response := f.write(t, method, path+"/123", "", "", authorization)
			assertResponse(t, response, http.StatusServiceUnavailable, errorJSON("busy", "The server is busy. Try again later."))
		}
	}
	if calls := f.telegramCalls.Load(); calls != 4 {
		t.Errorf("Telegram calls = %d, want one per Edit and none for View", calls)
	}
}

func TestChatListsAreIndependentAndIdempotent(t *testing.T) {
	now := time.Unix(123, 900)
	db := openConsoleTestStore(t, peerlist.Migrations())
	lists := startConsoleLists(t, db, func() time.Time { return now })
	f := newReadFixture(t, func(d *Deps) { d.Lists = lists })
	authorization := signedAuthorization(ownerID, "en", f.now)
	blacklist := detailPath + "/blacklist"
	operators := detailPath + "/operators"
	const maxPeer = 4503599627370495
	peer := "/" + strconv.FormatInt(maxPeer, 10)
	const empty = `{"entries":[],"next":null,"total":0}`
	const ok = `{"ok":true}`

	assertResponse(t, f.get(t, blacklist, authorization, "en"), http.StatusOK, empty)
	assertResponse(t, serveListWrite(t, f, http.MethodPut, blacklist+peer, authorization), http.StatusOK, ok)
	assertResponse(t, f.get(t, operators, authorization, "en"), http.StatusOK, empty)
	now = now.Add(time.Hour)
	assertResponse(t, f.write(t, http.MethodPut, blacklist+peer, "", "", authorization), http.StatusOK, ok)
	assertResponse(t, f.write(t, http.MethodPut, operators+peer, "", "", authorization), http.StatusOK, ok)
	if !lists.Operator(fixtureChatID, maxPeer) {
		t.Error("added operator is missing")
	}
	for range 2 {
		assertResponse(t, serveListWrite(t, f, http.MethodDelete, operators+peer, authorization), http.StatusOK, ok)
	}
	assertResponse(t, f.get(t, operators, authorization, "en"), http.StatusOK, empty)
	assertResponse(t, f.get(t, blacklist, authorization, "en"), http.StatusOK,
		fmt.Sprintf(`{"entries":[{"id":%d,"added_at":123}],"next":null,"total":1}`, maxPeer))
	assertResponse(t, f.write(t, http.MethodDelete, blacklist+peer, "", "", authorization), http.StatusOK, ok)
	if lists.Blacklisted(fixtureChatID, maxPeer) {
		t.Error("deleted blacklist entry is still present")
	}
	if want := [][2]int64{{fixtureChatID, maxPeer}, {fixtureChatID, maxPeer}}; !slices.Equal(f.declined, want) {
		t.Errorf("declined applications = %v, want one request per blacklist addition", f.declined)
	}
	if calls := f.telegramCalls.Load(); calls != 6 {
		t.Errorf("Telegram calls = %d, want one live ownership check per write and none for reads", calls)
	}
}

func TestChatListPaginationAndCapacity(t *testing.T) {
	for kind, size := range map[peerlist.Kind]int64{peerlist.Blacklist: 100_000, peerlist.Operators: 1000} {
		t.Run(string(kind), func(t *testing.T) {
			const addedAt = 123
			db := openConsoleTestStore(t, peerlist.Migrations())
			if err := db.WriteWait(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.Exec(`WITH RECURSIVE ids(id) AS (VALUES (1) UNION ALL SELECT id + 1 FROM ids WHERE id < ?)
					INSERT INTO peer_lists (list, chat_id, peer_id, added_at) SELECT ?, ?, id, ? FROM ids`,
					size, kind, fixtureChatID, addedAt)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			lists := startConsoleLists(t, db, func() time.Time { return time.Unix(addedAt+1, 0) })
			f := newReadFixture(t, func(d *Deps) { d.Lists = lists })
			path := detailPath + "/" + string(kind)
			authorization := signedAuthorization(ownerID, "en", f.now)
			assertResponse(t, f.write(t, http.MethodPut, fmt.Sprintf("%s/%d", path, size), "", "", authorization), http.StatusOK, `{"ok":true}`)
			for _, tc := range []struct{ lang, message string }{
				{"en", "This chat's list is full."},
				{"zh-Hans", "本群名单已满。"},
			} {
				response := f.write(t, http.MethodPut, fmt.Sprintf("%s/%d", path, size+1), "", "", signedAuthorization(ownerID, tc.lang, f.now))
				assertResponse(t, response, http.StatusConflict, errorJSON("limit_reached", tc.message))
			}
			const metric = `yabot_console_errors_total{code="limit_reached",level="info"}`
			if got := f.metrics.GetOrCreateCounter(metric).Get(); got != 2 {
				t.Errorf("%s = %d, want 2", metric, got)
			}
			for _, record := range f.assertBusinessLogs(t, "console request failed", "console request failed") {
				if string(record["level"]) != `"INFO"` || string(record["code"]) != `"limit_reached"` {
					t.Errorf("unexpected capacity log: %v", record)
				}
			}

			response := f.get(t, path, authorization, "en")
			assertChatListPage(t, response, 1, 50, addedAt, "50")
			response = f.get(t, fmt.Sprintf("%s?after=%d", path, size-50), authorization, "en")
			assertChatListPage(t, response, size-49, size, addedAt, "null")
			for _, after := range []int64{size, math.MaxInt64} {
				response := f.get(t, fmt.Sprintf("%s?after=%d", path, after), authorization, "en")
				assertResponse(t, response, http.StatusOK, fmt.Sprintf(`{"entries":[],"next":null,"total":%d}`, size))
			}
		})
	}
}

func TestChatListWritesRejectStaleAuthorization(t *testing.T) {
	const existingPeer = 17
	const missingPeer = 18
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		for _, tc := range []struct {
			name       string
			change     func(*chats.ChatSnapshot)
			duringEdit bool
		}{
			{"rejoined during live confirmation", func(chat *chats.ChatSnapshot) { chat.MemberEpoch++ }, true},
			{"rejoined before transaction", func(chat *chats.ChatSnapshot) { chat.MemberEpoch++ }, false},
			{"new owner before transaction", func(chat *chats.ChatSnapshot) { chat.OwnerID = otherUserID }, false},
			{"bot demoted before transaction", func(chat *chats.ChatSnapshot) { chat.State = chats.Onboarding }, false},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				db := openConsoleTestStore(t, peerlist.Migrations())
				lists := startConsoleLists(t, db, nil)
				if err := lists.Add(t.Context(), peerlist.Blacklist, fixtureChatID, existingPeer, nil); err != nil {
					t.Fatal(err)
				}
				var view fixtureChats
				backing := listTransactionHook{Store: db, beforeWrite: func() {
					if !tc.duringEdit {
						tc.change(&view[0])
					}
				}}
				clientLists := startConsoleLists(t, backing, nil)
				f := newConsoleFixture(t, fixtureOptions{transport: func(r *http.Request) (*http.Response, error) {
					if tc.duringEdit {
						tc.change(&view[0])
					}
					return claimMemberResponse(r, "creator")
				}}, func(d *Deps) {
					view = d.Chats.(fixtureChats)
					view[0].MemberEpoch = 12
					d.Lists = clientLists
				})
				peerID := missingPeer
				if method == http.MethodDelete {
					peerID = existingPeer
				}
				path := detailPath + "/blacklist/" + strconv.Itoa(peerID)
				response := f.write(t, method, path, "", "", signedAuthorization(ownerID, "en", f.now))
				assertResponse(t, response, http.StatusForbidden, errorJSON("forbidden", "Access denied."))
				entries, _, _, err := clientLists.Page(t.Context(), peerlist.Blacklist, fixtureChatID, 0)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 1 || entries[0].PeerID != existingPeer {
					t.Errorf("blacklist after rejected write = %+v, want only %d", entries, existingPeer)
				}
			})
		}
	}
}

type listPageOverride struct {
	*peerlist.Lists
	page func(context.Context, peerlist.Kind, int64, int64) ([]peerlist.Entry, int64, bool, error)
}

func (l listPageOverride) Page(ctx context.Context, kind peerlist.Kind, chatID, after int64) ([]peerlist.Entry, int64, bool, error) {
	return l.page(ctx, kind, chatID, after)
}

func (listPageOverride) Count(peerlist.Kind, int64) int { return 0 }

type listTransactionHook struct {
	*store.Store
	beforeWrite func()
}

func (s listTransactionHook) Write(op store.Op, done func(error)) error {
	return s.Store.Write(func(tx *sql.Tx) error {
		s.beforeWrite()
		return op(tx)
	}, done)
}

func startConsoleLists(t *testing.T, db peerlist.Store, now func() time.Time) *peerlist.Lists {
	t.Helper()
	lists, err := peerlist.New(peerlist.Deps{Store: db, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := lists.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return lists
}

type unreadListBody struct{ t *testing.T }

func (b unreadListBody) Read([]byte) (int, error) {
	b.t.Error("list handler read the request body")
	return 0, errors.New("unexpected read")
}

func serveListWrite(t *testing.T, f *consoleFixture, method, path, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, unreadListBody{t})
	req.Header.Set("Authorization", authorization)
	response := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(response, req)
	return response
}

func assertChatListPage(t *testing.T, response *httptest.ResponseRecorder, first, last, addedAt int64, next string) {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("page response = %d %s", response.Code, response.Body)
	}
	var page struct {
		Entries []struct {
			ID      int64 `json:"id"`
			AddedAt int64 `json:"added_at"`
		} `json:"entries"`
		Next json.RawMessage `json:"next"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != int(last-first+1) || string(page.Next) != next {
		t.Fatalf("page has %d entries, next = %s, want %d and %s", len(page.Entries), page.Next, last-first+1, next)
	}
	for i, entry := range page.Entries {
		if want := first + int64(i); entry.ID != want || entry.AddedAt != addedAt {
			t.Fatalf("entry %d = %+v, want ID %d, added_at %d", i, entry, want, addedAt)
		}
	}
}
