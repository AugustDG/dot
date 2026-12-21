package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/AugustDG/dot/internal/config"
	gitops "github.com/AugustDG/dot/internal/git"
	"github.com/AugustDG/dot/internal/platform"
	"github.com/AugustDG/dot/internal/tui"
	"github.com/spf13/cobra"
)

type syncOptions struct {
	message string
	dryRun  bool
}

type syncPlan struct {
	submodulePaths []string
	// pathspecs limit what the dotfiles repo commits; nil means everything.
	pathspecs []string
}

func syncCmd() *cobra.Command {
	opts := syncOptions{}

	cmd := &cobra.Command{
		Use:               "sync [modules...]",
		Short:             "Commit and push local changes, submodules first",
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: moduleNameCompletion,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSync(opts, args)
		},
	}

	cmd.Flags().StringVarP(&opts.message, "message", "m", "", `Commit message (default "Sync <repo>")`)
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show what would be committed and pushed")
	return cmd
}

func runSync(opts syncOptions, args []string) error {
	dotfilesDir := platform.DotfilesDir()
	modules, err := config.DiscoverModules(dotfilesDir)
	if err != nil {
		return err
	}

	plan, err := planSync(dotfilesDir, modules, args)
	if err != nil {
		return err
	}

	anySynced := false
	for _, submodulePath := range plan.submodulePaths {
		synced, err := syncRepo(filepath.Join(dotfilesDir, submodulePath), submodulePath, opts.message, opts.dryRun)
		if err != nil {
			return err
		}
		anySynced = anySynced || synced
	}

	synced, err := syncRoot(dotfilesDir, plan.pathspecs, opts.message, opts.dryRun)
	if err != nil {
		return err
	}
	if !anySynced && !synced {
		tui.OK("Everything clean and pushed.")
	}
	return nil
}

func planSync(dotfilesDir string, modules []config.Module, args []string) (syncPlan, error) {
	if len(args) == 0 {
		return syncPlan{submodulePaths: gitops.Submodules(dotfilesDir)}, nil
	}

	selected, err := resolveModuleArgs(modules, args)
	if err != nil {
		return syncPlan{}, err
	}

	plan := syncPlan{pathspecs: make([]string, 0, len(selected))}
	for _, mod := range selected {
		plan.submodulePaths = append(plan.submodulePaths, mod.SubmodulePaths...)
		plan.pathspecs = append(plan.pathspecs, mod.Name)
	}
	return plan, nil
}

// syncRepo commits and pushes the repo at path, recursing into its own
// submodules first so every pointer bump references an already-pushed commit.
// Returns whether anything was (or would be) committed or pushed. A submodule
// that was never checked out on this machine has nothing to sync and is skipped.
func syncRepo(path, name, message string, dryRun bool) (bool, error) {
	if !gitops.IsPopulated(path) {
		return false, nil
	}
	synced := false
	for _, submodulePath := range gitops.Submodules(path) {
		subSynced, err := syncRepo(
			filepath.Join(path, submodulePath),
			name+"/"+submodulePath,
			message,
			dryRun,
		)
		if err != nil {
			return synced, err
		}
		synced = synced || subSynced
	}

	if gitops.IsDirty(path) {
		if _, err := gitops.CurrentBranch(path); err != nil {
			// Submodules are normally on a detached HEAD. If a local branch is
			// already at this commit, attach to it (no content moves) so the
			// commit has a home; otherwise the user must pick a branch.
			branch, ok := gitops.AttachableBranch(path)
			if !ok {
				return synced, fmt.Errorf("%s has changes on a detached HEAD that diverges from every local branch; check out a branch first", name)
			}
			if dryRun {
				tui.Info("%s: would attach detached HEAD to %s (fast-forward), then commit", name, branch)
			} else {
				if err := gitops.AttachBranch(path, branch); err != nil {
					return synced, fmt.Errorf("%s: attach to %s: %w", name, branch, err)
				}
				tui.OK("%s: attached detached HEAD to %s", name, branch)
			}
		}
		if dryRun {
			msg := message
			if msg == "" {
				msg = syncMessage(gitops.ChangedPaths(path))
			}
			tui.Info("%s: would commit (%s)", name, msg)
		} else {
			if err := gitops.Add(path, "-A"); err != nil {
				return synced, fmt.Errorf("%s: stage: %w", name, err)
			}
			msg := message
			if msg == "" {
				msg = syncMessage(gitops.StagedPaths(path))
			}
			if err := gitops.Commit(path, msg); err != nil {
				return synced, fmt.Errorf("%s: commit: %w", name, err)
			}
			tui.OK("%s: committed (%s)", name, msg)
		}
		synced = true
	}

	pushed, err := push(path, name, dryRun)
	return synced || pushed, err
}

// syncRoot stages the changes under pathspecs (nil: the whole repo) in the
// dotfiles repo, then commits and pushes.
func syncRoot(dotfilesDir string, pathspecs []string, message string, dryRun bool) (bool, error) {
	synced := false

	if changed := gitops.ChangedPaths(dotfilesDir, pathspecs...); len(changed) > 0 {
		if _, err := gitops.CurrentBranch(dotfilesDir); err != nil {
			return false, fmt.Errorf("dotfiles repo has changes but is on a detached HEAD; check out a branch first")
		}
		if dryRun {
			msg := message
			if msg == "" {
				msg = syncMessage(changed)
			}
			tui.Info("dotfiles: would commit (%s)", msg)
			synced = true
		} else {
			if err := gitops.Add(dotfilesDir, append([]string{"-A", "--"}, pathspecs...)...); err != nil {
				return false, fmt.Errorf("dotfiles: stage: %w", err)
			}
			if gitops.HasStaged(dotfilesDir, pathspecs...) {
				msg := message
				if msg == "" {
					msg = syncMessage(gitops.StagedPaths(dotfilesDir, pathspecs...))
				}
				if err := gitops.Commit(dotfilesDir, msg, pathspecs...); err != nil {
					return false, fmt.Errorf("dotfiles: commit: %w", err)
				}
				tui.OK("dotfiles: committed (%s)", msg)
				synced = true
			}
		}
	}

	pushed, err := push(dotfilesDir, "dotfiles", dryRun)
	return synced || pushed, err
}

// push sends the repo's unpushed commits to its upstream. A branch with no
// upstream yet is pushed to the repo's remote and starts tracking it; a repo
// with no remote keeps its commits local and says so.
func push(path, name string, dryRun bool) (bool, error) {
	if gitops.HasUpstream(path) {
		if !gitops.HasUnpushed(path) {
			return false, nil
		}
		if dryRun {
			tui.Info("%s: would push", name)
			return true, nil
		}
		if err := gitops.Push(path); err != nil {
			return false, fmt.Errorf("%s: push: %w", name, err)
		}
		tui.OK("%s: pushed", name)
		return true, nil
	}

	if _, err := gitops.CurrentBranch(path); err != nil || !gitops.HasCommits(path) {
		return false, nil // detached HEAD (e.g. a clean submodule) or nothing to push
	}
	remote := gitops.DefaultRemote(path)
	if remote == "" {
		tui.Warn("%s: no remote, commits stay local (add one: git -C %s remote add origin <url>)", name, path)
		return false, nil
	}
	if dryRun {
		tui.Info("%s: would push to %s and track it", name, remote)
		return true, nil
	}
	if err := gitops.PushNewBranch(path, remote); err != nil {
		return false, fmt.Errorf("%s: push: %w", name, err)
	}
	tui.OK("%s: pushed to %s", name, remote)
	return true, nil
}

// syncMessage builds the default commit message when the user passes no -m,
// summarising the committed paths by their top-level area — e.g.
// "sync: cmd, internal, zsh". Replaces the old generic "Sync dotfiles".
func syncMessage(paths []string) string {
	groups := topLevelGroups(paths)
	if len(groups) == 0 {
		return "sync"
	}
	return "sync: " + strings.Join(groups, ", ")
}

// topLevelGroups returns the unique first path segments (or the whole name for
// root-level files), sorted, capped with a "+N more" marker so the subject
// line stays short.
func topLevelGroups(paths []string) []string {
	const max = 6
	seen := make(map[string]bool, len(paths))
	var groups []string
	for _, p := range paths {
		seg := p
		if i := strings.IndexByte(p, '/'); i >= 0 {
			seg = p[:i]
		}
		if seg != "" && !seen[seg] {
			seen[seg] = true
			groups = append(groups, seg)
		}
	}
	sort.Strings(groups)
	if len(groups) > max {
		groups = append(groups[:max:max], fmt.Sprintf("+%d more", len(groups)-max))
	}
	return groups
}
