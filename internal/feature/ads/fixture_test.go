package ads

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/i18n"
	"github.com/a0love/yabot/internal/platform/janitor"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/platform/store/storetest"
	"github.com/a0love/yabot/internal/platform/telegram"
	"github.com/a0love/yabot/internal/tenant/authz"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/erasure"
	"github.com/a0love/yabot/internal/tenant/moderation"
	"github.com/a0love/yabot/internal/tenant/peerlist"
	"github.com/a0love/yabot/internal/tenant/settings"
)

const (
	group      int64 = -100500
	otherGroup int64 = -100600
	shop       int64 = -100700 // The channel on the newcomer's profile.
	newcomer   int64 = 7001
	regular    int64 = 7002
)

var start = time.Unix(1_800_000_000, 0)

type fixture struct {
	t          *testing.T
	ads        *Ads
	db         *store.Store
	settings   *settings.Registry
	dispatcher *dispatch.Dispatcher
	router     *dispatch.Router
	gate       *erasure.Gate
	metrics    *metrics.Set
	log        *strings.Builder
	classifier *fakeClassifier
	chats      *fakeChats
	members    *fakeMembers
	telegram   *fakeTelegram
	moderation *fakeModeration
	janitor    fakeJanitor
	clock      *clock
	nextID     int
	etags      map[int64]string // Of the settings, by chat.

	mu      sync.Mutex
	reports []string // Kind and result of ServiceResult calls.
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// checkpoint is where a fake can be made to wait.
type checkpoint struct {
	mu      sync.Mutex
	gate    chan struct{}
	arrived chan struct{}
}

func (c *checkpoint) close() (gate, arrived chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gate, c.arrived = make(chan struct{}), make(chan struct{}, 512)
	return c.gate, c.arrived
}

// open lets later arrivals through. Those waiting go on when their gate closes.
func (c *checkpoint) open() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gate = nil
}

func (c *checkpoint) wait(ctx context.Context) error {
	c.mu.Lock()
	gate, arrived := c.gate, c.arrived
	c.mu.Unlock()
	if gate == nil {
		return nil
	}
	arrived <- struct{}{}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// fakeClassifier answers by the words in the text, or else in the name, bio and channel.
type fakeClassifier struct {
	checks    checkpoint // Of messages.
	profiles  checkpoint // Of profiles alone.
	slots     checkpoint // Before a review is sent.
	reviews   checkpoint
	mu        sync.Mutex
	checked   []string
	messages  []string // Like checked, with the sender.
	looks     []string // Profiles checked alone.
	reviewed  []string
	review    classifier.Verdict
	part      classifier.Part // Of reviews, instead of the text.
	adult     bool            // Of reviews.
	reviewErr error
}

func (c *fakeClassifier) Check(ctx context.Context, m classifier.Message) (classifier.Result, error) {
	text, point := m.Text, &c.checks
	c.mu.Lock()
	if m.Text == "" && m.Name == "" {
		point = &c.profiles
		c.looks = append(c.looks, summary(m))
	} else {
		c.checked = append(c.checked, text)
		c.messages = append(c.messages, summary(m))
	}
	c.mu.Unlock()
	if err := point.wait(ctx); err != nil {
		return classifier.Result{}, err
	}
	result := classifier.Result{Ad: classifier.No, Adult: strings.Contains(text, "nsfw"), Profile: strings.Contains(text, "my bio"), Model: "test"}
	switch {
	case strings.Contains(text, "panic"):
		panic(text)
	case strings.Contains(text, "broken"), m.Bio == "broken":
		return classifier.Result{}, fmt.Errorf("classifier /v1/check: status 500")
	case strings.Contains(text, "buy"):
		result.Ad, result.Part = classifier.Yes, classifier.Text
	case strings.Contains(text, "maybe"):
		result.Ad, result.Part = classifier.Unsure, classifier.Text
	case strings.Contains(m.Name, "maybe"):
		result.Ad, result.Part = classifier.Unsure, classifier.Name
	case strings.Contains(m.Bio, "maybe"):
		result.Ad, result.Part = classifier.Unsure, classifier.Bio
	case strings.Contains(m.Channel, "maybe"):
		result.Ad, result.Part = classifier.Unsure, classifier.Channel
	}
	return result, nil
}

func (c *fakeClassifier) Review(ctx context.Context, m classifier.Message, valid func() bool) (classifier.Result, error) {
	if err := c.slots.wait(ctx); err != nil {
		return classifier.Result{}, err
	}
	if !valid() {
		return classifier.Result{}, classifier.ErrStale
	}
	c.mu.Lock()
	c.reviewed = append(c.reviewed, summary(m))
	c.mu.Unlock()
	if err := c.reviews.wait(ctx); err != nil {
		return classifier.Result{}, err
	}
	if c.reviewErr != nil {
		return classifier.Result{}, c.reviewErr
	}
	result := classifier.Result{Ad: c.review, Part: cmp.Or(c.part, classifier.Text), Adult: c.adult,
		Profile: strings.Contains(m.Text, "my space") || strings.Contains(m.Text, "my bio"), Model: "test"}
	switch {
	case m.Bio == "broken":
		return classifier.Result{}, errors.New("status 502")
	case strings.Contains(m.Text, "cheap"):
		result.Ad, result.Part = classifier.Yes, classifier.Text
	case result.Profile && m.Bio == "" && m.Channel == "" && !strings.Contains(m.Text, "fine"):
		result.Ad, result.Part = classifier.Unsure, classifier.Text
	}
	return result, nil
}

func summary(m classifier.Message) string {
	parts := []string{m.Text, m.Name, m.Bio}
	if m.Channel != "" {
		parts = append(parts, strings.ReplaceAll(m.Channel, "\n", "/"))
	}
	return strings.Join(parts, "|")
}

func (c *fakeClassifier) texts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.checked...)
}

type fakeChats struct {
	mu    sync.Mutex
	chats map[int64]chats.ChatSnapshot
}

func (c *fakeChats) State(id int64) (chats.ChatSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	chat, ok := c.chats[id]
	return chat, ok
}

func (c *fakeChats) set(id int64, change func(*chats.ChatSnapshot)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	chat := c.chats[id]
	change(&chat)
	c.chats[id] = chat
}

// fakeMembers knows everyone as an ordinary member unless told otherwise.
type fakeMembers struct {
	mu    sync.Mutex
	known map[int64]authz.Member
	err   error
}

func (m *fakeMembers) Member(_ context.Context, userID, chatID int64) (authz.Member, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if chatID >= 0 {
		return authz.Member{}, fmt.Errorf("member lookup in chat %d", chatID)
	}
	if member, ok := m.known[userID]; ok && m.err == nil {
		return member, nil
	}
	return authz.Member{Present: true}, m.err
}

func (m *fakeMembers) set(userID int64, member authz.Member) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.known[userID] = member
}

func (m *fakeMembers) fail(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

// fakeTelegram answers getChat with a bio and getStickerSet with a title, and runs requests on their own goroutine, like the sender.
type fakeTelegram struct {
	t       *testing.T
	bot     *bot.Bot
	lookups checkpoint
	deletes checkpoint
	fail    bool
	bio     string            // Of the newcomer, instead of "see my channel". A dash stands for none.
	channel string            // The answer about the shop. The newcomer has no channel without one.
	title   string            // Of the shop, instead of "Shop".
	titles  map[string]string // By sticker set.

	mu          sync.Mutex
	looked      int      // Lookups so far.
	asked       []string // Sticker sets looked up.
	deleted     []string // Chat and message IDs of deleteMessage calls.
	deleteReply string   // Answers deleteMessage instead of success.
	onDelete    func()
}

func (s *fakeTelegram) RoundTrip(r *http.Request) (*http.Response, error) {
	bio := "see my channel"
	if s.bio != "" && r.FormValue("chat_id") == fmt.Sprint(newcomer) {
		bio = s.bio
	}
	body := fmt.Sprintf(`{"ok":true,"result":{"id":7001,"type":"private","bio":%q}}`, strings.TrimPrefix(bio, "-"))
	if s.channel != "" {
		body = fmt.Sprintf(`{"ok":true,"result":{"id":7001,"type":"private","bio":%q,"personal_chat":{"id":%d,"type":"channel","title":%q}}}`,
			strings.TrimPrefix(bio, "-"), shop, cmp.Or(s.title, "Shop"))
	}
	if r.FormValue("chat_id") == fmt.Sprint(shop) {
		body = s.channel
	}
	if s.fail {
		body = `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`
	}
	if set := r.FormValue("name"); strings.HasSuffix(r.URL.Path, "/getStickerSet") {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asked = append(s.asked, set)
		body = `{"ok":false,"error_code":400,"description":"Bad Request: STICKERSET_INVALID"}`
		if title := s.titles[set]; title != "" {
			body = fmt.Sprintf(`{"ok":true,"result":{"name":%q,"title":%q}}`, set, title)
		}
	} else if strings.HasSuffix(r.URL.Path, "/deleteMessage") {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.onDelete != nil {
			s.onDelete()
		}
		s.deleted = append(s.deleted, r.FormValue("chat_id")+" "+r.FormValue("message_id"))
		if body = s.deleteReply; body == "" {
			body = `{"ok":true,"result":true}`
		}
	} else if id := r.FormValue("chat_id"); id == "" || strings.HasPrefix(id, "-") && id != fmt.Sprint(shop) {
		s.t.Errorf("request for chat %q, want the sender or their channel", id)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func (s *fakeTelegram) Enqueue(r sender.Request) error {
	isLookup := r.Method == "getChat" || r.Method == "getStickerSet"
	// Without a chat of its own, a 429 could pause requests for every group.
	if isLookup && (r.ChatID <= 0 && r.ChatID != shop || r.Class != sender.Background || !r.NoRetry) {
		s.t.Errorf("%s for %d with class %v and NoRetry %v", r.Method, r.ChatID, r.Class, r.NoRetry)
	}
	if left := time.Until(r.Deadline); isLookup && (left <= 0 || left > 5*time.Second) {
		s.t.Errorf("%s expires in %v, want 5 seconds", r.Method, left)
	}
	if !isLookup {
		if r.Method != "deleteMessage" || r.ChatID >= 0 || r.Class != sender.Interactive || r.NoRetry {
			s.t.Errorf("%s for %d with class %v and NoRetry %v", r.Method, r.ChatID, r.Class, r.NoRetry)
		}
		// It may have to wait for the send rate.
		if left := time.Until(r.Deadline); !r.Deadline.IsZero() && (left < 50*time.Second || left > time.Minute) {
			s.t.Errorf("deleteMessage expires in %v, want a minute", left)
		}
	}
	go func() {
		if r.Method == "getChat" {
			s.mu.Lock()
			s.looked++
			s.mu.Unlock()
			_ = s.lookups.wait(context.Background())
		} else if r.Method == "deleteMessage" {
			_ = s.deletes.wait(context.Background())
		}
		err := r.Do(context.Background(), s.bot)
		r.Done(sender.Result{Outcome: telegram.Classify(err), Err: err})
	}()
	return nil
}

// fakeModeration bans like the real one: only while valid holds, and with a blacklist entry unless it fails.
type fakeModeration struct {
	mu        sync.Mutex
	blacklist map[string]bool // By chat and user ID.
	outcome   moderation.Outcome
	err       error
	onBan     func() // Runs before valid is checked.
}

func (m *fakeModeration) Ban(_ context.Context, chatID int64, chatType models.ChatType, userID int64, valid func() bool) (moderation.Outcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onBan != nil {
		m.onBan()
	}
	switch {
	case m.err != nil:
		return "", m.err
	case chatType != models.ChatTypeSupergroup:
		return "", fmt.Errorf("chat type %q", chatType)
	case !valid():
		return "", peerlist.ErrStale
	}
	if m.outcome != moderation.TargetAdmin {
		m.blacklist[fmt.Sprint(chatID, " ", userID)] = true
	}
	return m.outcome, nil
}

func (m *fakeModeration) Remove(_ context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if kind != peerlist.Blacklist || !valid() {
		return false, peerlist.ErrStale
	}
	key := fmt.Sprint(chatID, " ", peerID)
	found := m.blacklist[key]
	delete(m.blacklist, key)
	return found, nil
}

func (m *fakeModeration) blacklisted() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.blacklist))
}

type fakeJanitor map[string]janitorJob

type janitorJob struct {
	every time.Duration
	run   func(context.Context) (int, error)
}

func (j fakeJanitor) Register(name string, every time.Duration, run func(context.Context) (int, error)) {
	j[name] = janitorJob{every, run}
}

func newFixture(t *testing.T) *fixture { return newFixtureIn(t, storetest.TempDir(t), true) }

func openStore(t *testing.T, dir string, log *slog.Logger, ads []store.Migration) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), store.Deps{
		Dir: dir, CacheKiB: 1024, WriteQueue: 512, CheckpointInterval: time.Hour, BackupKeep: 1, Log: log, Metrics: metrics.NewSet(),
		Health: noHealth{}, Fatal: func(component string, err error) { t.Errorf("%s: %v", component, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Stop(context.Background()); err != nil {
			t.Errorf("stop store: %v", err)
		}
	})
	if err := errors.Join(db.Migrate(t.Context(), ads, settings.Migrations()), db.Start(t.Context())); err != nil {
		t.Fatal(err)
	}
	return db
}

func newFixtureIn(t *testing.T, dir string, hasClassifier bool) *fixture {
	t.Helper()
	f := &fixture{
		t: t, gate: erasure.New(), metrics: metrics.NewSet(), log: &strings.Builder{}, classifier: &fakeClassifier{review: classifier.Yes},
		chats: &fakeChats{chats: map[int64]chats.ChatSnapshot{}}, members: &fakeMembers{known: map[int64]authz.Member{}}, telegram: &fakeTelegram{t: t},
		moderation: &fakeModeration{blacklist: map[string]bool{}, outcome: moderation.Removed}, janitor: fakeJanitor{}, clock: &clock{now: start}, etags: map[int64]string{},
	}
	for _, id := range []int64{group, otherGroup} {
		f.chats.chats[id] = chats.ChatSnapshot{ChatID: id, Type: models.ChatTypeSupergroup, State: chats.Active, MemberEpoch: 1}
	}
	log := slog.New(slog.NewTextHandler(f.log, nil))
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var err error
	f.telegram.bot, err = bot.New("1:token", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Second, &http.Client{Transport: f.telegram}))
	check(err)
	f.db = openStore(t, dir, log, Migrations())
	stop := func(c interface{ Stop(context.Context) error }) func() {
		return func() {
			if err := c.Stop(context.Background()); err != nil {
				t.Errorf("stop %T: %v", c, err)
			}
		}
	}
	f.dispatcher, err = dispatch.New(dispatch.Deps{Shards: 4, Inbox: 64, TicketsPerShard: 512, MailboxPerEntity: 16, Log: log, Metrics: f.metrics})
	check(err)
	f.router = dispatch.NewRouter(f.dispatcher, dispatch.RouterDeps{Log: log, Metrics: f.metrics})
	catalog := i18n.New(i18n.Deps{})
	jobs := janitor.New(janitor.Deps{Log: log, Metrics: metrics.NewSet()})
	f.settings, err = settings.New(settings.Deps{Store: f.db, Catalog: catalog, Janitor: jobs, Erasure: f.gate, AuditRetention: time.Hour,
		Metrics: metrics.NewSet(), Log: log})
	check(err)
	deps := Deps{
		Dispatcher: f.dispatcher, Router: f.router, Store: f.db, Sender: f.telegram, Chats: f.chats, Members: f.members,
		Moderation: f.moderation, Lists: f.moderation, Settings: f.settings,
		Catalog: catalog, Janitor: f.janitor, Erasure: f.gate, StatsLocation: time.FixedZone("test", 8*3600), Now: f.clock.Now, Log: log, Metrics: f.metrics,
		ServiceResult: f.report,
	}
	if hasClassifier {
		deps.Classifier = f.classifier
	}
	f.ads, err = New(deps)
	check(err)
	f.settings.Freeze()
	check(f.settings.Start(t.Context()))
	check(f.dispatcher.Start(t.Context()))
	t.Cleanup(stop(f.dispatcher))
	check(f.ads.Start(t.Context()))
	t.Cleanup(stop(f.ads))
	if hasClassifier && f.ads.settings.Get(group).Enabled {
		f.etags[group] = `"1"`
	} else if hasClassifier {
		f.configure(group, `{"enabled":true}`)
	}
	return f
}

type noHealth struct{}

func (noHealth) Register(string, func() error) {}

func (f *fixture) configure(chatID int64, patch string) {
	f.t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(patch), &fields); err != nil {
		f.t.Fatal(err)
	}
	actor := settings.Actor{UserID: 1, Erasure: f.gate.Mark()}
	etag, ok := f.etags[chatID]
	if !ok {
		etag = `"0"`
	}
	result, err := f.settings.Patch(f.t.Context(), feature, chatID, actor, fields, etag, func() bool { return true })
	if err != nil {
		f.t.Fatalf("configure %d with %s: %v", chatID, patch, err)
	}
	f.etags[chatID] = result.ETag
}

func user(id int64) *models.User {
	return &models.User{ID: id, FirstName: "Mika", LastName: "Lind", Username: "mika_example"}
}

func member(id int64) models.ChatMember {
	return models.ChatMember{Type: models.ChatMemberTypeMember, Member: &models.ChatMemberMember{User: user(id)}}
}

func outside(id int64) models.ChatMember {
	return models.ChatMember{Type: models.ChatMemberTypeLeft, Left: &models.ChatMemberLeft{User: user(id)}}
}

func admin(id int64) models.ChatMember {
	return models.ChatMember{Type: models.ChatMemberTypeAdministrator, Administrator: &models.ChatMemberAdministrator{User: *user(id)}}
}

func restricted(id int64, isMember bool) models.ChatMember {
	return models.ChatMember{Type: models.ChatMemberTypeRestricted, Restricted: &models.ChatMemberRestricted{User: user(id), IsMember: isMember}}
}

func (f *fixture) accept(u *models.Update) {
	f.nextID++
	u.ID = int64(f.nextID)
	f.router.Accept(u, f.clock.Now())
}

func (f *fixture) change(chatID int64, before, after models.ChatMember) {
	f.accept(&models.Update{ChatMember: &models.ChatMemberUpdated{
		Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup}, Date: int(f.clock.Now().Unix()), OldChatMember: before, NewChatMember: after,
	}})
}

func (f *fixture) join(chatID, userID int64)  { f.change(chatID, outside(userID), member(userID)) }
func (f *fixture) leave(chatID, userID int64) { f.change(chatID, member(userID), outside(userID)) }

// exempt does what calling a record of the sender harmless does.
func (f *fixture) exempt(chatID, userID int64) {
	f.t.Helper()
	k := keyOf(chatID, userID)
	if err := f.ads.submit(f.t.Context(), k, func(_ context.Context, sh *dispatch.Shard) { f.ads.exempt(sh, k) }); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) say(chatID, userID int64, text string) {
	f.send(chatID, userID, models.Message{Text: text})
}

func (f *fixture) send(chatID, userID int64, m models.Message) {
	f.nextID++
	m.ID, m.Chat, m.From, m.Date = f.nextID, models.Chat{ID: chatID, Type: models.ChatTypeSupergroup}, user(userID), int(f.clock.Now().Unix())
	f.accept(&models.Update{Message: &m})
}

// edit changes a message that was sent at the start of the test.
func (f *fixture) edit(chatID int64, from *models.User, id int, text string) {
	f.accept(&models.Update{EditedMessage: &models.Message{
		ID: id, Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup}, From: from, Date: int(start.Unix()),
		EditDate: int(f.clock.Now().Unix()), Text: text,
	}})
}

func (f *fixture) sayAs(chatID, userID int64, firstName, text string) {
	f.nextID++
	f.accept(&models.Update{Message: &models.Message{
		ID: f.nextID, Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup}, From: &models.User{ID: userID, FirstName: firstName},
		Date: int(f.clock.Now().Unix()), Text: text,
	}})
}

// barrier returns once every accepted update has reached its shard's handler.
func (f *fixture) barrier() {
	f.t.Helper()
	if err := f.dispatcher.RunOnAll(context.Background(), func(_ context.Context, _ *dispatch.Shard, done func(error)) { done(nil) }); err != nil {
		f.t.Fatal(err)
	}
}

// settle returns once every accepted update has been handled and every check has finished and been written.
func (f *fixture) settle() {
	f.t.Helper()
	f.waitForChecks()
	if err := f.db.WriteWait(context.Background(), func(*sql.Tx) error { return nil }); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) waitForChecks() {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for idle := 0; idle < 2; {
		f.barrier()
		f.ads.mu.Lock()
		running := f.ads.inFlight
		f.ads.mu.Unlock()
		if running == 0 {
			idle++
			continue
		}
		idle = 0
		if time.Now().After(deadline) {
			f.t.Fatalf("%d checks still running", running)
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *fixture) sweepRecords() {
	f.t.Helper()
	job := f.janitor["ad_records"]
	if job.every != time.Hour {
		f.t.Fatalf("records are deleted every %v, want 1h", job.every)
	}
	for err := janitor.ErrBacklog; errors.Is(err, janitor.ErrBacklog); {
		if _, err = job.run(f.t.Context()); err != nil && !errors.Is(err, janitor.ErrBacklog) {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) rows(query string, args ...any) []string {
	f.t.Helper()
	rows, err := f.db.Read().Query(query, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	found := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			f.t.Fatal(err)
		}
		found = append(found, value)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return found
}

func (f *fixture) records() []string {
	f.t.Helper()
	return f.rows(`SELECT user_id || ' ' || kind || ' ' || source || ' ' || message_state || ' ' || member_state || ' ' || text
		FROM ad_records ORDER BY id`)
}

func (f *fixture) report(kind string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports = append(f.reports, fmt.Sprint(kind, " ", ok))
}

func (f *fixture) counter(name string) uint64 { return f.metrics.GetOrCreateCounter(name).Get() }
