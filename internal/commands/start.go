package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/daemon"
	"github.com/moffa90/pr-sentinel/internal/state"
	"github.com/moffa90/pr-sentinel/internal/ui"
	"github.com/moffa90/pr-sentinel/internal/web"
	"github.com/spf13/cobra"
)

func NewStartCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "start",
		Short:        "Start watching repos for new PRs",
		Long:         "Polls watched repositories for new PRs and runs Claude Code reviews automatically.",
		RunE:         runStart,
		SilenceUsage: true,
	}
	cmd.Flags().BoolP("daemon", "d", false, "Run as launchd daemon (detached)")
	cmd.Flags().Bool("once", false, "Run a single poll cycle and exit")
	cmd.Flags().Bool("daemon-mode", false, "Internal flag for launchd invocation")
	_ = cmd.Flags().MarkHidden("daemon-mode")
	return cmd
}

func NewStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the review daemon",
		RunE:  runStop,
	}
}

func runStart(cmd *cobra.Command, args []string) error {
	daemonFlag, _ := cmd.Flags().GetBool("daemon")
	onceFlag, _ := cmd.Flags().GetBool("once")
	daemonMode, _ := cmd.Flags().GetBool("daemon-mode")

	if daemonFlag {
		return startDaemon()
	}

	cfg, err := config.Load(config.DefaultConfigPath())
	if err != nil {
		return fmt.Errorf("loading config: %w\nRun `pr-sentinel init` first", err)
	}

	if len(cfg.Repos) == 0 {
		return fmt.Errorf("no repos configured — run `pr-sentinel init` first")
	}

	// launchd captures stdout/stderr without rotation; log to a rotating file instead.
	if daemonMode {
		level := slog.LevelInfo
		if verbose, _ := cmd.Flags().GetBool("verbose"); verbose {
			level = slog.LevelDebug
		}
		logFile := daemon.SetupDaemonLogging(level)
		defer logFile.Close()
	}

	// Open state store
	dbPath := state.DefaultDBPath()
	store, err := state.Open(dbPath)
	if err != nil {
		return fmt.Errorf("opening state store: %w", err)
	}
	defer store.Close()

	// Build notifier
	notify := daemon.BuildNotifier(cfg)

	// Setup context with signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		cancel()
	}()

	if !daemonMode {
		liveCount := 0
		dryCount := 0
		for _, r := range cfg.Repos {
			if r.Mode == config.ModeLive {
				liveCount++
			} else {
				dryCount++
			}
		}

		fmt.Println(ui.Banner("Watching"))
		fmt.Println()
		fmt.Printf("  Tracking %d repos  ·  Poll every %s  ·  %d live · %d dry-run\n\n",
			len(cfg.Repos), cfg.PollInterval, liveCount, dryCount)
	}

	if onceFlag {
		result := daemon.RunPollCycle(ctx, cfg, store, notify)
		if result.Errors > 0 {
			return fmt.Errorf("poll cycle completed with %d errors", result.Errors)
		}
		return nil
	}

	if cfg.Web.Enabled {
		startStatusPage(ctx, cfg, store, !daemonMode)
	}

	err = daemon.RunDaemon(ctx, cfg, store, notify)
	if errors.Is(err, context.Canceled) {
		fmt.Println() // newline after ^C
		return nil
	}
	return err
}

// startStatusPage serves the read-only status page in the background until
// ctx is cancelled. A failure to serve (e.g. the port is taken) is logged and
// leaves the daemon running: reviews matter more than the page.
func startStatusPage(ctx context.Context, cfg config.Config, store *state.Store, announce bool) {
	src := web.Sources{
		Store: store,
		// Follow config edits like the daemon's hot reload does; keep the last
		// good config if the file is mid-edit or invalid.
		Config: func() config.Config {
			if fresh, err := config.Load(config.DefaultConfigPath()); err == nil {
				return fresh
			}
			return cfg
		},
		Health:      daemon.ReadHealth,
		Activity:    daemon.Activity,
		RequestPoll: daemon.RequestPoll,
		ConfigPath:  config.DefaultConfigPath(),
	}
	if announce {
		fmt.Printf("  Status page: %s\n", ui.BrandStyle.Render("http://"+cfg.Web.Listen+"/"))
		host, port, _ := net.SplitHostPort(cfg.Web.Listen) // checked by Validate
		if ip := net.ParseIP(host); cfg.Web.AllowLAN && host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			if name, err := os.Hostname(); err == nil {
				fmt.Printf("  From the LAN (view only): %s\n", ui.BrandStyle.Render("http://"+name+":"+port+"/"))
			}
		}
		fmt.Println()
	}
	go func() {
		if err := web.Serve(ctx, cfg.Web.Listen, web.NewHandler(src)); err != nil {
			slog.Error("status page unavailable", "listen", cfg.Web.Listen, "error", err)
		}
	}()
}

func startDaemon() error {
	if err := daemon.InstallPlist(); err != nil {
		return fmt.Errorf("installing plist: %w", err)
	}

	if err := daemon.LoadPlist(); err != nil {
		return fmt.Errorf("loading daemon: %w", err)
	}

	fmt.Printf("\n  %s Daemon started\n", ui.IconCheck)
	fmt.Printf("  Logs: %s\n\n", ui.MutedStyle.Render(daemon.DaemonLogPath()))
	return nil
}

func runStop(cmd *cobra.Command, args []string) error {
	if !daemon.IsRunning() {
		fmt.Printf("\n  %s Daemon is not running\n\n", ui.IconCircle)
		return nil
	}

	if err := daemon.UnloadPlist(); err != nil {
		return fmt.Errorf("stopping daemon: %w", err)
	}

	fmt.Printf("\n  %s Daemon stopped\n\n", ui.IconCheck)
	return nil
}
