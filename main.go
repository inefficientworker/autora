package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/inefficientworker/autora/bot"
	"github.com/inefficientworker/autora/config"
	"github.com/inefficientworker/autora/oci"
	"github.com/inefficientworker/autora/scheduler"
	"github.com/inefficientworker/autora/store"
)

var version = "dev"

type notifierBridge struct {
	bot *bot.Bot
}

func (n *notifierBridge) NotifySuccess(ctx context.Context, task *store.Task, result *oci.LaunchResult) {
	if n.bot != nil {
		n.bot.NotifySuccess(ctx, task, result)
	}
}

func main() {
	configPath := flag.String("config", "config.json", "path to JSON configuration file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("autora %s\n", version)
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: cfg.SlogLevel(),
	}))
	slog.SetDefault(logger)

	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		logger.Error("failed to open sqlite store", "path", cfg.Database.Path, "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Warn("failed to close sqlite store", "error", err)
		}
	}()

	ociMgr, err := oci.NewManager(cfg.Profiles)
	if err != nil {
		logger.Error("failed to initialize OCI manager", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	bridge := &notifierBridge{}
	sched := scheduler.New(
		st,
		ociMgr,
		bridge,
		scheduler.WithLocation(cfg.Location()),
		scheduler.WithLogger(logger),
	)

	tgBot, err := bot.New(cfg.Telegram, st, sched, ociMgr, cfg.Location(), logger)
	if err != nil {
		logger.Error("failed to initialize telegram bot", "error", err)
		os.Exit(1)
	}
	bridge.bot = tgBot

	if err := sched.Start(ctx); err != nil {
		logger.Error("failed to start scheduler", "error", err)
		os.Exit(1)
	}

	logger.Info("autora started", "version", version, "profiles", ociMgr.Profiles(), "timezone", cfg.Location().String())

	tgBot.Start(ctx)

	logger.Info("shutting down scheduler...")
	sched.Stop()
	logger.Info("autora stopped cleanly")
}
