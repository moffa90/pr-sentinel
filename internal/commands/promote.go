package commands

import (
	"errors"
	"fmt"

	"github.com/moffa90/pr-sentinel/internal/config"
	"github.com/moffa90/pr-sentinel/internal/ui"
	"github.com/spf13/cobra"
)

// NewPromoteCmd creates the promote command to switch a repo to live mode.
func NewPromoteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "promote <repo>",
		Short: "Switch a repository to live mode (reviews are posted to GitHub)",
		Args:  cobra.ExactArgs(1),
		RunE:  runPromote,
	}
}

// NewDemoteCmd creates the demote command to switch a repo to dry-run mode.
func NewDemoteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "demote <repo>",
		Short: "Switch a repository to dry-run mode (reviews saved locally)",
		Args:  cobra.ExactArgs(1),
		RunE:  runDemote,
	}
}

func runPromote(cmd *cobra.Command, args []string) error {
	return setMode(args[0], config.ModeLive)
}

func runDemote(cmd *cobra.Command, args []string) error {
	return setMode(args[0], config.ModeDryRun)
}

func setMode(repoName, mode string) error {
	cfgPath := config.DefaultConfigPath()
	hash, err := config.FileHash(cfgPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	// UpdateRepos rather than Save: it keeps the file's comments and the
	// other repos as they are, and refuses if the file changes underneath.
	_, err = config.UpdateReposAs(cfgPath, hash, "cli", func(repos []config.RepoConfig) ([]config.RepoConfig, error) {
		c := config.Config{Repos: repos}
		if err := c.SetRepoMode(repoName, mode); err != nil {
			return nil, err
		}
		return c.Repos, nil
	})
	if errors.Is(err, config.ErrConfigChanged) {
		return fmt.Errorf("the config file changed while setting the mode (the dashboard or an editor saved it); run the command again")
	}
	if err != nil {
		return fmt.Errorf("setting mode: %w", err)
	}

	badge := ui.ModeBadge(mode)
	fmt.Printf("%s %s is now %s\n", ui.IconCheck, ui.BrandStyle.Render(repoName), badge)
	return nil
}
