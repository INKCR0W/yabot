package peerlist_test

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const nameTestToken = "900:name-test-token"

// memberReplies maps a user_id to the Bot API response body for getChatMember.
var memberReplies = map[string]string{
	"1": `{"ok":true,"result":{"status":"member","user":{"id":1,"first_name":"Ann","last_name":"Lee","username":"ann"}}}`,
	"2": `{"ok":false,"error_code":400,"description":"Bad Request: user not found"}`,
	"3": `{"ok":true,"result":{"status":"administrator","user":{"id":3,"first_name":"Bo"}}}`,
	"5": `{"ok":true,"result":{"status":"creator","user":{"id":5,"first_name":"Eve","last_name":"Fox","username":"evefox"},"is_anonymous":false}}`,
	"4": `{"ok":true,"result":{"status":"kicked","user":{"id":4,"first_name":"Cy","last_name":"Do","username":"cydo"},"until_date":0}}`,
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type heldQueue chan sender.Request

func (q heldQueue) Enqueue(req sender.Request) error {
	q <- req
	return nil
}

func newMemberClient(t *testing.T) *bot.Bot {
	t.Helper()
	client, err := bot.New(nameTestToken, bot.WithSkipGetMe(), bot.WithHTTPClient(0, &http.Client{Transport: roundTripFunc(
		func(r *http.Request) (*http.Response, error) {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				return nil, err
			}
			if !strings.HasSuffix(r.URL.Path, "/getChatMember") || r.Form.Get("chat_id") != "-100" {
				t.Errorf("request = %s %v, want getChatMember in chat -100", r.URL.Path, r.Form)
			}
			body := memberReplies[r.Form.Get("user_id")]
			status := http.StatusOK
			if strings.Contains(body, `"ok":false`) {
				status = http.StatusBadRequest
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func answer(t *testing.T, client *bot.Bot, req sender.Request) {
	t.Helper()
	err := req.Do(context.Background(), client)
	if err != nil && strings.Contains(err.Error(), nameTestToken) {
		t.Error("lookup error contains the bot token")
	}
	req.Done(sender.Result{Outcome: telegram.Classify(err), Err: err, Attempts: 1})
}

func memberLookups(userIDs ...int64) []peerlist.NameLookup {
	lookups := make([]peerlist.NameLookup, len(userIDs))
	for i, id := range userIDs {
		lookups[i] = peerlist.MemberLookup(-100, id)
	}
	return lookups
}

func TestLookupNamesSubmitsAllBeforeAnyAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newMemberClient(t)
		queue := make(heldQueue)
		now := time.Now()
		results := make(chan []peerlist.NameResult, 1)
		go func() { results <- peerlist.LookupNames(t.Context(), queue, memberLookups(1, 2, 3, 4, 5)) }()

		var held []sender.Request
		for range 5 {
			req := <-queue
			if req.Class != sender.Background || !req.NoRetry || req.Method != "getChatMember" || req.ChatID != -100 ||
				!req.Deadline.Equal(now.Add(peerlist.NameTimeout)) {
				t.Errorf("request = %s %s chat %d NoRetry=%t deadline %s", req.Class, req.Method, req.ChatID, req.NoRetry, req.Deadline)
			}
			held = append(held, req)
		}
		for i := len(held) - 1; i >= 0; i-- {
			answer(t, client, held[i])
		}

		got := <-results
		want := []peerlist.PeerName{{Name: "Ann Lee", Username: "ann"}, {}, {Name: "Bo"}, {Name: "Cy Do", Username: "cydo"}, {Name: "Eve Fox", Username: "evefox"}}
		found := []bool{true, false, true, true, true}
		for i, result := range got {
			if result.PeerName != want[i] || result.Found() != found[i] {
				t.Errorf("result %d = %+v found=%t, want %+v found=%t", i, result.PeerName, result.Found(), want[i], found[i])
			}
		}
		if !got[1].Missing() {
			t.Errorf("unknown user result = %+v, want missing", got[1].Result)
		}
	})
}

// slowQueue takes a second to admit each request and then holds it.
type slowQueue chan sender.Request

func (q slowQueue) Enqueue(req sender.Request) error {
	time.Sleep(time.Second)
	q <- req
	return nil
}

func TestLookupNamesStopsWaitingAtSharedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newMemberClient(t)
		queue := make(slowQueue, 2)
		start := time.Now()
		results := make(chan []peerlist.NameResult, 1)
		go func() { results <- peerlist.LookupNames(t.Context(), queue, memberLookups(1, 3)) }()

		hung, second := <-queue, <-queue
		for _, req := range []sender.Request{hung, second} {
			if !req.Deadline.Equal(start.Add(peerlist.NameTimeout)) {
				t.Errorf("deadline = %s, want %s for every lookup", req.Deadline, start.Add(peerlist.NameTimeout))
			}
		}
		answer(t, client, second)
		got := <-results
		// Admission took 2s, so waiting a fresh NameTimeout after it would return at 7s.
		if elapsed := time.Since(start); elapsed != peerlist.NameTimeout {
			t.Errorf("LookupNames returned after %s, want %s", elapsed, peerlist.NameTimeout)
		}
		if got[0].Found() || got[0].PeerName != (peerlist.PeerName{}) || got[1].PeerName != (peerlist.PeerName{Name: "Bo"}) {
			t.Errorf("results = %+v, want the hung lookup empty and the answered one named", got)
		}
		answer(t, client, hung)
	})
}

func TestLookupNamesStopsWaitingWhenRequestEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newMemberClient(t)
		queue := make(heldQueue)
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		results := make(chan []peerlist.NameResult, 1)
		go func() { results <- peerlist.LookupNames(ctx, queue, memberLookups(1)) }()

		hung := <-queue
		cancel()
		got := <-results
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("LookupNames returned %s after cancellation, want immediately", elapsed)
		}
		if got[0].Found() || got[0].PeerName != (peerlist.PeerName{}) {
			t.Errorf("result = %+v, want an empty unfinished lookup", got[0])
		}
		answer(t, client, hung)
	})
}

type enqueueFunc func(sender.Request) error

func (f enqueueFunc) Enqueue(req sender.Request) error { return f(req) }

func TestLookupNamesSkipsRejectedLookups(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reject func(call int) bool
		want   []peerlist.PeerName
	}{
		{"some rejected", func(call int) bool { return call == 2 },
			[]peerlist.PeerName{{Name: "Ann Lee", Username: "ann"}, {}, {Name: "Cy Do", Username: "cydo"}}},
		{"all rejected", func(int) bool { return true }, []peerlist.PeerName{{}, {}, {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := newMemberClient(t)
				calls := 0
				queue := enqueueFunc(func(req sender.Request) error {
					calls++
					if tc.reject(calls) {
						return sender.ErrBusy
					}
					answer(t, client, req)
					return nil
				})
				start := time.Now()
				got := peerlist.LookupNames(t.Context(), queue, memberLookups(1, 3, 4))
				if elapsed := time.Since(start); elapsed != 0 {
					t.Errorf("LookupNames returned after %s, want immediately once admitted lookups finished", elapsed)
				}
				for i, result := range got {
					if result.PeerName != tc.want[i] {
						t.Errorf("result %d = %+v, want %+v", i, result.PeerName, tc.want[i])
					}
				}
			})
		})
	}
}

func TestPreviewNameIsInteractive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newMemberClient(t)
		now := time.Now()
		queue := enqueueFunc(func(req sender.Request) error {
			if req.Class != sender.Interactive || !req.NoRetry || !req.Deadline.Equal(now.Add(peerlist.NameTimeout)) {
				t.Errorf("request = %s NoRetry=%t deadline %s", req.Class, req.NoRetry, req.Deadline)
			}
			answer(t, client, req)
			return nil
		})
		got := peerlist.PreviewName(t.Context(), queue, peerlist.MemberLookup(-100, 1))
		if !got.Found() || got.PeerName != (peerlist.PeerName{Name: "Ann Lee", Username: "ann"}) {
			t.Errorf("preview = %+v, want Ann Lee", got)
		}
	})
}

func TestParseNameIDs(t *testing.T) {
	ids := make([]string, peerlist.MaxNameIDs)
	full := make([]int64, peerlist.MaxNameIDs)
	for i := range ids {
		ids[i], full[i] = strconv.Itoa(i+1), int64(i+1)
	}
	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"ids=7", []int64{7}},
		{"ids=3,1,4503599627370495", []int64{3, 1, 4503599627370495}},
		{"ids=" + strings.Join(ids, ","), full},
		{"ids=" + strings.Join(ids, ",") + ",21", nil},
		{"", nil}, {"ids=", nil}, {"ids=0", nil}, {"ids=-1", nil}, {"ids=x", nil}, {"ids=1,1", nil}, {"ids=1,", nil},
		{"ids=1%2C2", []int64{1, 2}}, {"ids=1&ids=2", nil}, {"ids=4503599627370496", nil}, {"ids=%zz", nil},
	} {
		got, ok := peerlist.ParseNameIDs(tc.query)
		if ok != (tc.want != nil) || !slices.Equal(got, tc.want) {
			t.Errorf("ParseNameIDs(%q) = %v, %t, want %v", tc.query, got, ok, tc.want)
		}
	}
}

func TestDisplayNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  peerlist.PeerName
		want peerlist.PeerName
	}{
		{"user with both names", peerlist.UserName(&models.User{FirstName: "Ann", LastName: "Lee", Username: "ann"}),
			peerlist.PeerName{Name: "Ann Lee", Username: "ann"}},
		{"user without last name", peerlist.UserName(&models.User{FirstName: "Ann"}), peerlist.PeerName{Name: "Ann"}},
		{"unknown user", peerlist.UserName(nil), peerlist.PeerName{}},
		{"private chat", peerlist.ChatName(&models.ChatFullInfo{Type: models.ChatTypePrivate, FirstName: "Bo", Username: "bo"}),
			peerlist.PeerName{Name: "Bo", Username: "bo"}},
		{"supergroup", peerlist.ChatName(&models.ChatFullInfo{Type: models.ChatTypeSupergroup, Title: "Room", Username: "room"}),
			peerlist.PeerName{Name: "Room", Username: "room"}},
		{"channel", peerlist.ChatName(&models.ChatFullInfo{Type: models.ChatTypeChannel, Title: "News"}),
			peerlist.PeerName{Name: "News"}},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: name = %+v, want %+v", tc.name, tc.got, tc.want)
		}
	}
}
