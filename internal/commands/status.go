package commands

import (
	"fmt"
	"time"

	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/daemon"
	"github.com/moffa90/pr-sentinel/internal/reviewer"
	"github.com/moffa90/pr-sentinel/internal/state"
	"github.com/moffa90/pr-sentinel/internal/ui"
	"github.com/spf13/cobra"
)

// NewStatusCmd creates the status command showing daemon and repo overview.
func NewStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show daemon status, daily review count, and repo overview",
		RunE:  runStatus,
	}
}

func runStatus(cmd *cobra.Command, args []string) error {
	fmt.Println(ui.Banner("Status"))
	fmt.Println()

	// Daemon status
	if daemon.IsRunning() {
		fmt.Printf("%s Daemon: %s\n", ui.IconCheck, ui.SuccessStyle.Render("running"))
		health, hErr := daemon.ReadHealth()
		if hErr == nil {
			age := time.Since(health.LastPoll).Round(time.Second)
			fmt.Printf("  Last poll: %s ago  |  Cycles: %d  |  Last errors: %d\n",
				age, health.CycleCount, health.LastErrors)
			if health.UsageLimited(time.Now()) {
				hint := reviewer.UsageLimitHint
				if at := health.ClaudeLimitResetsAt; at != nil {
					hint = "resets at " + at.Local().Format("Mon 15:04")
				}
				fmt.Printf("%s Claude CLI: %s — %s\n", ui.IconDot,
					ui.WarningStyle.Render("usage limit reached, reviews paused"), hint)
			}
			if health.ClaudeAuthError != "" {
				fmt.Printf("%s Claude CLI: %s — %s\n", ui.IconCross,
					ui.ErrorStyle.Render("not logged in, reviews paused"),
					reviewer.LoginHint)
			}
		}
	} else {
		fmt.Printf("%s Daemon: %s\n", ui.IconDot, ui.MutedStyle.Render("not running"))
	}

	// Load config
	cfg, err := config.Load(config.DefaultConfigPath())
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	// Daily review count from state store
	dbPath := state.DefaultDBPath()
	store, err := state.Open(dbPath)
	if err != nil {
		fmt.Printf("%s Could not open state store: %s\n", ui.IconCross, ui.MutedStyle.Render(err.Error()))
	} else {
		defer store.Close()
		// UTC, the day the daemon counts its budget in.
		today := time.Now().UTC().Format("2006-01-02")
		count, countErr := store.GetDailyCount(today)
		if countErr == nil {
			fmt.Printf("%s Model runs today (UTC): %s / %d\n",
				ui.IconDot,
				ui.BrandStyle.Render(fmt.Sprintf("%d", count)),
				cfg.MaxReviewsPerDay,
			)
		}
		cost, costErr := store.DailyCost(today)
		if costErr == nil && cost > 0 {
			fmt.Printf("%s Cost today: %s\n",
				ui.IconDot,
				ui.BrandStyle.Render(fmt.Sprintf("$%.4f", cost)),
			)
		}
	}

	// Schedule status
	if !cfg.Schedule.IsEmpty() {
		now := time.Now()
		if cfg.Schedule.IsActive(now) {
			fmt.Printf("%s Schedule: %s\n", ui.IconCheck, ui.SuccessStyle.Render("active"))
		} else {
			next := cfg.Schedule.NextWindowOpen(now)
			if !next.IsZero() {
				fmt.Printf("%s Schedule: %s (opens %s)\n", ui.IconDot,
					ui.MutedStyle.Render("paused"),
					ui.BrandStyle.Render(next.Format("Mon 15:04 MST")))
			} else {
				fmt.Printf("%s Schedule: %s\n", ui.IconDot, ui.MutedStyle.Render("paused"))
			}
		}
	}

	fmt.Println()

	// Repo table
	if len(cfg.Repos) == 0 {
		fmt.Println(ui.MutedStyle.Render("No repositories configured."))
		return nil
	}

	headers := []string{"Repository", "Mode", "Path"}
	var rows [][]string
	for _, repo := range cfg.Repos {
		rows = append(rows, []string{
			repo.Name,
			ui.ModeBadge(repo.Mode),
			repo.Path,
		})
	}

	fmt.Println(ui.StatusTable(headers, rows))
	fmt.Println()

	return nil
}
