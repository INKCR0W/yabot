// Package ads checks the messages in a group for advertisements and adult content.
package ads

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"io/fs"
	"log/slog"
	"sync"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/go-telegram/bot/models"

	"github.com/a0love/yabot/internal/platform/classifier"
	"github.com/a0love/yabot/internal/platform/dispatch"
	"github.com/a0love/yabot/internal/platform/i18n"
	"github.com/a0love/yabot/internal/platform/janitor"
	"github.com/a0love/yabot/internal/platform/sender"
	"github.com/a0love/yabot/internal/platform/store"
	"github.com/a0love/yabot/internal/tenant/authz"
	"github.com/a0love/yabot/internal/tenant/chats"
	"github.com/a0love/yabot/internal/tenant/erasure"
	"github.com/a0love/yabot/internal/tenant/moderation"
	"github.com/a0love/yabot/internal/tenant/peerlist"
	"github.com/a0love/yabot/internal/tenant/settings"
)

const (
	SpaceAds     dispatch.Space = 5
	feature                     = "ads"
	memberRoute                 = "ads_member"
	messageRoute                = "ads_message"
)

type Classifier interface {
	Check(ctx context.Context, m classifier.Message) (classifier.Result, error)
	Review(ctx context.Context, m classifier.Message, valid func() bool) (classifier.Result, error)
}

type Deps struct {
	// Classifier is nil without a classifier service. Nothing is checked then, but data stored earlier is still
	// deleted when it expires or someone asks for it.
	Classifier Classifier
	Dispatcher *dispatch.Dispatcher
	Router     interface{ Register(dispatch.Route) }
	Store      *store.Store
	Sender     interface{ Enqueue(sender.Request) error }
	Chats      interface {
		State(chatID int64) (chats.ChatSnapshot, bool)
	}
	Members interface {
		Member(ctx context.Context, userID, chatID int64) (authz.Member, error)
	}
	Moderation interface {
		Ban(ctx context.Context, chatID int64, chatType models.ChatType, userID int64, valid func() bool) (moderation.Outcome, error)
	}
	Lists interface {
		Remove(ctx context.Context, kind peerlist.Kind, chatID, peerID int64, valid func() bool) (bool, error)
	}
	Settings *settings.Registry
	Catalog  interface {
		Register(string, fs.FS) error
		T(string, string, i18n.Args) string
	}
	Janitor interface {
		Register(string, time.Duration, func(context.Context) (int, error))
	}
	Erasure *erasure.Gate
	// ServiceResult learns whether a check ("ad_check") or an AI review ("ad_review") worked. It must return quickly.
	ServiceResult func(kind string, ok bool)
	StatsLocation *time.Location
	Now           func() time.Time
	Log           *slog.Logger
	Metrics       *metrics.Set
}

type Ads struct {
	deps     Deps
	settings *settings.Handle[adSettings]
	shards   *dispatch.Local[exemptions]
	titles   titles
	looks    looks

	// ctx ends when Stop begins and cancels every running check.
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	inFlight int
	checks   sync.WaitGroup
}

// New must run before settings are frozen and before the dispatcher, the router and the janitor start.
func New(d Deps) (*Ads, error) {
	if d.Dispatcher == nil || d.Router == nil || d.Store == nil || d.Sender == nil || d.Chats == nil || d.Members == nil ||
		d.Moderation == nil || d.Lists == nil || d.Settings == nil || d.Catalog == nil || d.Janitor == nil || d.Erasure == nil ||
		d.ServiceResult == nil || d.StatsLocation == nil {
		return nil, errors.New("ads: missing required dependency")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	a := &Ads{deps: d, looks: looks{running: make(chan struct{}, maxLooks), seed: maphash.MakeSeed()}}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.shards = dispatch.NewLocal(d.Dispatcher, func() exemptions { return exemptions{} })
	d.Janitor.Register("ad_records", time.Hour, func(ctx context.Context) (int, error) {
		return janitor.Sweep(ctx, d.Store, expireRecords(d.Now))
	})
	if d.Classifier == nil {
		return a, nil
	}

	if err := d.Catalog.Register(feature, translations); err != nil {
		return nil, err
	}
	a.settings = registerSettings(d.Settings)
	d.Dispatcher.RegisterSpace(feature, SpaceAds)
	d.Router.Register(dispatch.Route{
		Name: memberRoute, Kinds: dispatch.KindChatMember.Mask(),
		// Also while the feature is off: whoever comes back in the meantime is no longer exempt.
		Match: func(u *models.Update) bool { return joinedOrLeft(u.ChatMember) },
		Key: func(u *models.Update) dispatch.Key {
			return keyOf(u.ChatMember.Chat.ID, memberOf(u.ChatMember).ID)
		},
		Handle: a.handleMember,
	})
	d.Router.Register(dispatch.Route{
		Name: messageRoute, Kinds: dispatch.KindMessage.Mask() | dispatch.KindEditedMessage.Mask(),
		// Whether the sender is exempt is decided on the shard: they may have joined again in the same batch of updates.
		Match: func(u *models.Update) bool {
			m := messageIn(u)
			return isCheckable(m) && a.settings.Get(m.Chat.ID).Enabled
		},
		Key: func(u *models.Update) dispatch.Key {
			m := messageIn(u)
			return keyOf(m.Chat.ID, m.From.ID)
		},
		Handle: a.handleMessage,
	})
	return a, nil
}

func keyOf(chatID, userID int64) dispatch.Key {
	return dispatch.Key{Space: SpaceAds, A: chatID, B: userID}
}

func (*Ads) Name() string { return feature }

// Start requires a running store and dispatcher.
func (a *Ads) Start(ctx context.Context) error {
	if a.deps.Classifier == nil {
		// Departures go unnoticed without the service, so these rows would stay forever.
		if err := a.deps.Store.WriteWait(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`DELETE FROM ad_exempt`)
			return err
		}); err != nil {
			return fmt.Errorf("delete exempt senders: %w", err)
		}
		return nil
	}
	if err := a.restoreExemptions(ctx); err != nil {
		return fmt.Errorf("restore exempt senders: %w", err)
	}
	return nil
}

// Stop cancels running checks and waits until they have recorded what they did.
func (a *Ads) Stop(ctx context.Context) error {
	a.mu.Lock() // No check begins after the cancellation.
	a.cancel()
	a.mu.Unlock()
	done := make(chan struct{})
	go func() {
		a.checks.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *Ads) count(name string) {
	if a.deps.Metrics != nil {
		a.deps.Metrics.GetOrCreateCounter(name).Inc()
	}
}
