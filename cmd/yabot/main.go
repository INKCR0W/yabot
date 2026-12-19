package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"

	"github.com/VictoriaMetrics/metrics"

	"github.com/INKCR0W/yabot/internal/platform/app"
	"github.com/INKCR0W/yabot/internal/platform/config"
	"github.com/INKCR0W/yabot/internal/platform/obs"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
)

var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	flags := flag.NewFlagSet("yabot", flag.ContinueOnError)
	configPath := flags.String("config", "config.toml", "path to the TOML configuration file")
	showVersion := flags.Bool("version", false, "print the version and exit")
	checkOnly := flags.Bool("check", false, "check that this program can start with the configuration and database, then exit")
	// Argument values are never echoed in case a secret was passed by mistake.
	flags.SetOutput(io.Discard)
	err := flags.Parse(os.Args[1:])
	if err == nil && flags.NArg() > 0 {
		err = errors.New("unexpected positional arguments")
	}
	if err != nil {
		flags.SetOutput(os.Stderr)
		if errors.Is(err, flag.ErrHelp) {
			flags.Usage()
			return 0
		}
		fmt.Fprintln(os.Stderr, "invalid command line arguments")
		flags.Usage()
		return 2
	}
	if *showVersion {
		if _, err := fmt.Println(version); err != nil {
			slog.Error("print version", "error", err)
			return 1
		}
		return 0
	}

	if *checkOnly {
		return printCheck(context.Background(), *configPath, os.LookupEnv, os.Stdout, os.Stderr)
	}

	cfg, err := config.Load(*configPath, os.LookupEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		return 1
	}
	// The runtime treats an empty GOMEMLIMIT as unset.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(config.MemoryLimitBytes)
	}
	logger, err := obs.NewLogger(os.Stderr, cfg.Log.Level, cfg.Log.Format)
	if err != nil {
		slog.Error("create logger", "error", err)
		return 1
	}

	set := metrics.NewSet()
	health := obs.NewHealth()
	runner := app.NewRunner(logger)
	skew := telegram.NewTimeSkew(logger, set)
	client, err := telegram.New(telegram.Config{
		Token:     cfg.Telegram.Token.Reveal(),
		ServerURL: cfg.Telegram.APIServer,
		Skew:      skew,
		Log:       logger,
		IdleConns: config.SenderWorkers + config.SenderMessageWorkers,
	})
	if err != nil {
		logger.Error("create Telegram client", "error", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("starting YaBot",
		"version", version, "go_version", runtime.Version(), "gomemlimit_bytes", debug.SetMemoryLimit(-1),
		"config_path", *configPath, "admin_listen", cfg.Admin.Listen, "http_listen", cfg.HTTP.Listen)
	me, status := checkTelegram(ctx, client, skew, logger)
	if status != startupOK {
		return exitCode(status)
	}

	components, err := assemble(ctx, assembly{
		cfg: cfg, log: logger, metrics: set, health: health, fatal: runner.Fatal(), client: client, skew: skew, me: me,
	})
	if err != nil {
		if ctx.Err() != nil {
			logger.Info("YaBot interrupted during startup", "error", err)
			return 0
		}
		logger.Error("assemble YaBot", "error", err)
		return 1
	}
	// The Runner logs every failure it returns: fatal reports and component start errors.
	// Its other errors (a nil or duplicate component, a second Run) cannot happen with the fixed list above.
	if err := runner.Run(ctx, components...); err != nil {
		return 1
	}
	logger.Info("YaBot stopped")
	return 0
}

func exitCode(status startupStatus) int {
	if status == startupFailed {
		return 1
	}
	return 0
}
