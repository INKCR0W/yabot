package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/feature/ads"
	"github.com/INKCR0W/yabot/internal/feature/commands"
	"github.com/INKCR0W/yabot/internal/feature/guard"
	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/classifier"
	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/dispatch"
	"github.com/INKCR0W/yabot/internal/platform/httpx"
	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/ingress"
	"github.com/INKCR0W/yabot/internal/platform/janitor"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/api"
	"github.com/INKCR0W/yabot/internal/platform/miniapp/static"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/release"
	"github.com/INKCR0W/yabot/internal/platform/scheduler"
	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/access"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/chats"
	"github.com/INKCR0W/yabot/internal/tenant/console"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/maintainer"
	"github.com/INKCR0W/yabot/internal/tenant/moderation"
	"github.com/INKCR0W/yabot/internal/tenant/notify"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/prefs"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
	"github.com/INKCR0W/yabot/internal/verifier"
	"github.com/INKCR0W/yabot/internal/verifier/turnstile"
)

// storeStopTimeout matches the Runner's per-component stop limit.
const storeStopTimeout = 10 * time.Second

// assembly holds what every component is built from. cfg must come from config.Load,
// because several modules rely on its cross-field validation instead of repeating it.
type assembly struct {
	cfg     config.Config
	log     *slog.Logger
	metrics *metrics.Set
	health  *obs.Health
	fatal   app.Fatal
	client  *telegram.Client
	skew    *telegram.TimeSkew
	me      telegram.Me
	// releases and switcher are shared with run, which replaces the process after shutdown.
	releases *release.Manager
	switcher *switcher
	updater  *release.Updater // Nil if update checks are off.
	listener net.Listener     // Inherited HTTP listener. Nil means that the server opens its own.
	// version is the running one. rolledBack is the failed release that it replaced, or empty.
	version, rolledBack string
	updateTimes         release.UpdateTimes
}

// assemble opens and migrates the store and builds every component without starting any.
// It returns the start order; the Runner stops them in reverse. On error the store is already closed.
func assemble(ctx context.Context, a assembly) ([]app.Component, error) {
	cfg := a.cfg
	db, err := store.Open(ctx, store.Deps{
		Dir: cfg.Store.Dir, CacheKiB: config.StoreCacheKiB, WriteQueue: config.StoreWriteQueue,
		CheckpointInterval: config.StoreCheckpointInterval, BackupKeep: cfg.Store.BackupKeep,
		Log: a.log, Metrics: a.metrics, Health: a.health, Fatal: a.fatal,
	})
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	components, err := a.build(ctx, db)
	if err != nil {
		stopStore(db, a.log)
		return nil, err
	}
	return components, nil
}

func migrations() [][]store.Migration {
	return [][]store.Migration{
		peerlist.Migrations(), settings.Migrations(), chats.Migrations(),
		guard.Migrations(), ads.Migrations(), maintainer.Migrations(), ingress.Migrations(), prefs.Migrations(),
	}
}

func (a assembly) build(ctx context.Context, db *store.Store) ([]app.Component, error) {
	cfg, log, set := a.cfg, a.log, a.metrics
	if err := db.Migrate(ctx, migrations()...); err != nil {
		return nil, fmt.Errorf("migrate store: %w", err)
	}
	hmacKey, err := cfg.Security.HMACKeyBytes()
	if err != nil {
		return nil, err
	}

	catalog := i18n.New(i18n.Deps{Metrics: set, Log: log})
	d, err := dispatch.New(dispatch.Deps{
		Shards: config.DispatchShards, Inbox: config.DispatchInbox, TicketsPerShard: config.DispatchTicketsPerShard,
		MailboxPerEntity: config.DispatchMailboxPerEntity, Log: log, Metrics: set,
	})
	if err != nil {
		return nil, err
	}
	router := dispatch.NewRouter(d, dispatch.RouterDeps{Log: log, Metrics: set})
	tasks, err := scheduler.New(scheduler.Deps{Dispatcher: d, Clock: scheduler.SystemClock(), Log: log, Metrics: set})
	if err != nil {
		return nil, err
	}
	outbound, err := sender.New(sender.Deps{
		Bot: a.client.Bot, Log: log, Metrics: set, Workers: config.SenderWorkers,
		ReservedDeadline: config.SenderReservedDeadline, ReservedDecision: config.SenderReservedDecision,
		CapInteractive: config.SenderCapInteractive, CapBackground: config.SenderCapBackground,
		MessageRPS: cfg.Sender.MessageRPS, MessageBurst: cfg.Sender.MessageBurst, MessageWorkers: config.SenderMessageWorkers,
		ClassWeights: [4]int{config.SenderWeightDeadline, config.SenderWeightDecision, config.SenderWeightInteractive, config.SenderWeightBackground},
		ChatQueue:    config.SenderChatQueue, MaxRetries: config.SenderMaxRetries,
	})
	if err != nil {
		return nil, err
	}
	// A global pause reports "degraded: ..." and turns /healthz unhealthy until it ends.
	a.health.Register(outbound.Name(), outbound.HealthCheck)
	jobs := janitor.New(janitor.Deps{Log: log, Metrics: set})
	jobs.Register("backup", janitor.BackupCheckEvery, janitor.BackupTask(db, cfg.Store.BackupKeep, nil))
	deadLetters := ingress.DeadLetterSweeper(cfg.Retention.DeadLetter.Std(), time.Now)
	jobs.Register("dead_letter", time.Hour, func(ctx context.Context) (int, error) {
		return janitor.Sweep(ctx, db, deadLetters)
	})

	gate := erasure.New()
	preferences, err := prefs.New(prefs.Deps{Store: db, Erasure: gate})
	if err != nil {
		return nil, err
	}
	registry, err := settings.New(settings.Deps{
		Store: db, Catalog: catalog, Janitor: jobs, Erasure: gate,
		AuditRetention: cfg.Retention.SettingsAudit.Std(), Metrics: set, Log: log,
	})
	if err != nil {
		return nil, err
	}
	lists, err := peerlist.New(peerlist.Deps{Store: db})
	if err != nil {
		return nil, err
	}
	notifier, err := notify.New(notify.Deps{Sender: outbound, Log: log, Metrics: set})
	if err != nil {
		return nil, err
	}
	managers, err := access.New(access.Deps{Lists: lists, Erasure: gate, Log: log})
	if err != nil {
		return nil, err
	}
	var classify maintainer.Classifier
	if cfg.Ads.ServiceURL != "" {
		classify = classifier.New(cfg.Ads.ServiceURL)
	}
	lateGuard, lateAds := &latePurger{}, &latePurger{}
	view, err := chats.New(chats.Deps{
		Store: db, Dispatcher: d, Router: router, Sender: outbound, Notifier: notifier, Banned: lists.Banned,
		Janitor: jobs, Purgers: []contract.ChatPurger{registry, lateGuard, lateAds, lists}, Catalog: catalog,
		UserLanguage: preferences.Language, ObserveAdmins: managers.ObserveAdmins, Erasure: gate, Log: log, Metrics: set,
		BotID: a.me.ID, BotUsername: a.me.Username, AsksToDelete: classify != nil, AcceptNewChats: cfg.Tenant.AcceptNewChats,
		RemovedRetention: cfg.Retention.RemovedChat.Std(), IdleLeaveAfter: cfg.Tenant.IdleLeaveAfter.Std(),
	})
	if err != nil {
		return nil, err
	}
	authorizer, err := authz.New(authz.Deps{Chats: view, Managers: managers, Reporter: view, Sender: outbound, Log: log, Metrics: set})
	if err != nil {
		return nil, err
	}

	h := cfg.HTTP
	server := httpx.New(httpx.Deps{
		Listen: h.Listen, Listener: a.listener, TrustedProxyHeader: h.TrustedProxyHeader, MaxInflight: h.MaxInflight,
		IPRPS: h.IPRPS, IPBurst: h.IPBurst, Metrics: set, Log: log, Fatal: a.fatal,
	})
	a.switcher.dupListener = server.DupListener
	miniApp, err := api.New(api.Deps{
		Server: server, BotToken: cfg.Telegram.Token.Reveal(), MaxAge: cfg.Security.InitDataMaxAge.Std(),
		UserRPS: h.UserRPS, UserBurst: h.UserBurst, Catalog: catalog, Metrics: set, Log: log,
		UserLanguage: preferences.Language,
	})
	if err != nil {
		return nil, err
	}
	pages, err := static.New(static.Deps{})
	if err != nil {
		return nil, err
	}
	pages.Register(server)

	verifiers := new(verifier.Registry)
	t := cfg.Turnstile
	check, err := turnstile.New(turnstile.Deps{
		SiteKey: t.SiteKey, Secret: t.Secret.Reveal(), Hostname: h.PublicHost(), HMACKey: hmacKey,
		Timeout: config.TurnstileTimeout, Concurrency: config.TurnstileConcurrency, Log: log, Metrics: set,
	})
	if err != nil {
		return nil, err
	}
	if err := verifiers.Register(check); err != nil {
		return nil, err
	}
	// Maintainers and readiness need each other. Readiness is assigned before anything starts.
	var readiness *release.Readiness
	var updates *maintainer.Updates
	if a.updater != nil {
		updates = &maintainer.Updates{
			Router: router, Dispatcher: d, Updater: a.updater, ReleasesURL: releasesURL,
			Ready: func() bool { return readiness.Ready() }, CheckNow: func() { readiness.CheckNow() },
			Switch: a.switcher.switchTo,
		}
	}
	maintainers, err := maintainer.New(maintainer.Deps{
		Maintainers: cfg.Maintainer.UserIDs, Store: db, Chats: view, Lists: lists, Settings: registry,
		Sender: outbound, Catalog: catalog, UserLanguage: preferences.Language, API: miniApp, Log: log, Metrics: set,
		Version: a.version, Updates: updates, Classifier: classify,
	})
	if err != nil {
		return nil, err
	}
	miniApp.Mount(maintainers)

	statsLocation, err := cfg.Stats.Location()
	if err != nil {
		return nil, err
	}
	joins, err := guard.New(guard.Deps{
		API: miniApp, Dispatcher: d, Router: router, Store: db, Sender: outbound, Scheduler: tasks,
		Chats: view, Reporter: view, Notifier: notifier, UserLanguage: preferences.Language,
		Settings: registry, Verifiers: verifiers, Catalog: catalog, Janitor: jobs, Skew: a.skew, Now: time.Now,
		Log: log, Metrics: set, Blacklisted: lists.Blacklisted, PublicBaseURL: h.PublicBaseURL, BotUsername: a.me.Username, HMACKey: hmacKey,
		PresentBudget: config.GuardPresentBudget, BacklogCutoff: config.GuardBacklogCutoff,
		MaxActivePerChat: config.GuardMaxActivePerChat, MaxActiveTotal: config.GuardMaxActiveTotal, RaidWeight: config.SenderRaidWeight,
		StatsLocation: statsLocation, ServiceResult: maintainers.ServiceResult, Classifier: classify, Erasure: gate,
	})
	if err != nil {
		return nil, err
	}
	lateGuard.ChatPurger = joins
	bans, err := moderation.New(moderation.Deps{
		Authz: authorizer, Lists: lists, DeclinePending: joins.DeclineBlacklisted, Chats: view, Sender: outbound,
	})
	if err != nil {
		return nil, err
	}
	adChecks, err := ads.New(ads.Deps{
		Classifier: classify, Dispatcher: d, Router: router, Store: db, Sender: outbound, Chats: view, Members: authorizer,
		Moderation: bans, Lists: lists, Settings: registry, Catalog: catalog, Janitor: jobs, Erasure: gate, StatsLocation: statsLocation,
		ServiceResult: maintainers.ServiceResult, Log: log, Metrics: set,
	})
	if err != nil {
		return nil, err
	}
	lateAds.ChatPurger = adChecks

	summarizers := []contract.Summarizer{joins, adChecks}
	if cfg.Telegram.Commands {
		groupCommands, err := commands.New(commands.Deps{
			Router: router, Dispatcher: d, Sender: outbound, Chats: view, Authz: authorizer, Lists: lists, Moderation: bans,
			Settings: registry, Catalog: catalog, UserLanguage: preferences.Language, BotID: a.me.ID,
			BotUsername: a.me.Username, PublicBaseURL: h.PublicBaseURL, Log: log, Metrics: set,
		})
		if err != nil {
			return nil, err
		}
		summarizers = append(summarizers, groupCommands)
	}
	if err := managers.RegisterSettings(registry, catalog); err != nil {
		return nil, err
	}
	summarizers = append(summarizers, managers)

	var adLog contract.AdLog // Stays nil without a classifier service, which hides the records.
	if classify != nil {
		adLog = adChecks
	}
	owners, err := console.New(console.Deps{
		API: miniApp, Authz: authorizer, Chats: view, Settings: registry, Lists: lists, Moderation: bans, Sender: outbound, Erasure: gate,
		Prefs: preferences, Summarizers: summarizers, Applications: joins, Ads: adLog, Stats: joins,
		// Guard runs first because its call time sets the cutoff for deleting applications.
		UserErasers: []contract.UserEraser{joins, adChecks, view, registry, preferences, lists},
		Maintainer:  maintainers.IsMaintainer, HasClassifier: classify != nil,
		Log: log, Metrics: set,
	})
	if err != nil {
		return nil, err
	}
	miniApp.Mount(owners)

	readiness = release.NewReadiness(release.ReadinessDeps{
		Manager: a.releases, Updater: a.updater, Channel: maintainers.UpdateChannel, OnUpdate: maintainers.OfferUpdate,
		// Polling begins right after this component starts.
		OnReady: func(isConfirmed bool, online time.Time) {
			if isConfirmed {
				maintainers.NotifyUpdated(a.updateTimes.Durations(online))
			} else if a.rolledBack != "" {
				maintainers.NotifyRolledBack(a.rolledBack)
			}
		},
	})
	poller, err := ingress.New(ingress.Deps{
		Source: ingress.TelegramSource(a.client), Router: router, Store: db, Skew: a.skew, Fatal: a.fatal,
		PollTimeout: cfg.Telegram.PollTimeout.Std(), SettleTimeout: config.TelegramSettleTimeout,
		TransientBudget: config.TelegramTransientBudget, PoisonThreshold: config.TelegramPoisonThreshold,
		Log: log, Metrics: set, OnFirstPoll: readiness.PollSucceeded,
	})
	if err != nil {
		return nil, err
	}
	admin := obs.NewAdmin(obs.AdminDeps{Listen: cfg.Admin.Listen, Metrics: set, Health: a.health, Log: log, Fatal: a.fatal})

	return []app.Component{
		admin, db, d, tasks, outbound,
		lists, registry, preferences, view, maintainers, joins, adChecks,
		jobs, server, readiness, poller,
		newBotSetup(a.client.Bot, catalog, cfg.Telegram.Commands, classify != nil, h.PublicBaseURL, log),
	}, nil
}

// stopStore closes a store whose components could not be built.
func stopStore(db *store.Store, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), storeStopTimeout)
	defer cancel()
	if err := db.Stop(ctx); err != nil {
		log.Error("close store", "error", err)
	}
}
