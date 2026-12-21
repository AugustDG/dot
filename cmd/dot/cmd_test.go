package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AugustDG/dot/internal/config"
	gitops "github.com/AugustDG/dot/internal/git"
	"github.com/AugustDG/dot/internal/tui"
)

func TestValidateModuleName(t *testing.T) {
	valid := []string{"nvim", "zsh", "my-module", "mod_1"}
	for _, n := range valid {
		if err := validateModuleName(n); err != nil {
			t.Errorf("validateModuleName(%q) unexpected error: %v", n, err)
		}
	}
	invalid := []string{"", ".", "..", ".hidden", "a/b", "a\\b"}
	for _, n := range invalid {
		if err := validateModuleName(n); err == nil {
			t.Errorf("validateModuleName(%q) expected error", n)
		}
	}
}

func TestFirstError(t *testing.T) {
	if err := firstError([]error{nil, nil}); err != nil {
		t.Errorf("all-nil should be nil, got %v", err)
	}
	e := errors.New("boom")
	if err := firstError([]error{nil, e, nil}); !errors.Is(err, e) {
		t.Errorf("single error should be returned, got %v", err)
	}
	multi := firstError([]error{errors.New("a"), errors.New("b")})
	if multi == nil {
		t.Error("multiple errors should produce a non-nil error")
	}
}

func TestWithin(t *testing.T) {
	dir := "/home/u/repo"
	if !within("/home/u/repo/x", dir) {
		t.Error("nested path should be within")
	}
	if within("/home/u/other", dir) {
		t.Error("sibling path should not be within")
	}
}

func TestScaffoldModule(t *testing.T) {
	dir := t.TempDir()
	moduleDir, created, err := scaffoldModule(dir, "newmod", "a desc", []string{"darwin"})
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("expected created=true on first scaffold")
	}
	data, err := os.ReadFile(filepath.Join(moduleDir, "module.toml"))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := config.LoadModule(moduleDir)
	if err != nil {
		t.Fatalf("scaffolded module.toml does not parse: %v\n%s", err, data)
	}
	if mod.Name != "newmod" || mod.Description != "a desc" {
		t.Errorf("parsed module = %+v", mod)
	}
	if len(mod.OS) != 1 || mod.OS[0] != "darwin" {
		t.Errorf("os = %v", mod.OS)
	}

	// Second call must report not-created.
	if _, created, _ := scaffoldModule(dir, "newmod", "", nil); created {
		t.Error("expected created=false when module already exists")
	}
}

func TestResolveModuleArgs(t *testing.T) {
	mods := []config.Module{{Name: "a"}, {Name: "b"}}
	got, err := resolveModuleArgs(mods, []string{"b"})
	if err != nil || len(got) != 1 || got[0].Name != "b" {
		t.Fatalf("resolveModuleArgs returned %v, %v", got, err)
	}
	if _, err := resolveModuleArgs(mods, []string{"missing"}); err == nil {
		t.Error("unknown module should error")
	}
}

func names(mods []config.Module) []string {
	var out []string
	for _, m := range mods {
		out = append(out, m.Name)
	}
	return out
}

// TestRunAdoptRollback verifies that when a later path fails to adopt, an
// earlier already-moved file is restored to its original $HOME location rather
// than left moved-but-unstowed. It does not require the stow binary because the
// failure occurs before the stow step.
func TestRunAdoptRollback(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	df := filepath.Join(root, "df")
	mustMkdir(t, home)
	mustMkdir(t, filepath.Join(df, "m"))
	t.Setenv("HOME", home)
	t.Setenv("DOT_DIR", df)

	aPath := filepath.Join(home, ".a")
	bPath := filepath.Join(home, ".b")
	mustWriteFile(t, aPath, "aaa")
	mustWriteFile(t, bPath, "bbb")
	// Conflicting .b already in the module makes the second adopt fail.
	mustWriteFile(t, filepath.Join(df, "m", "module.toml"), "name='m'")
	mustWriteFile(t, filepath.Join(df, "m", ".b"), "existing")

	if err := runAdopt("m", []string{aPath, bPath}); err == nil {
		t.Fatal("expected error when the second path conflicts")
	}

	fi, err := os.Lstat(aPath)
	if err != nil {
		t.Fatalf(".a was not restored to $HOME: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Error(".a should be a regular file after rollback, not a symlink")
	}
	if data, _ := os.ReadFile(aPath); string(data) != "aaa" {
		t.Error(".a content lost after rollback")
	}
	if _, err := os.Lstat(filepath.Join(df, "m", ".a")); err == nil {
		t.Error("module should not retain .a after rollback")
	}
}

// TestRestoreFromModuleUnfoldsParent verifies rollback restores a file even
// when stow folded its parent directory into a single symlink (so the original
// path resolves through the symlink and a naive same-inode rename would no-op).
func TestRestoreFromModuleUnfoldsParent(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	repo := filepath.Join(root, "repo")
	module := filepath.Join(repo, "m")
	mustMkdir(t, filepath.Join(module, ".config", "foo"))
	absRepo, _ := filepath.Abs(repo)

	dest := filepath.Join(module, ".config", "foo", "bar.conf")
	mustWriteFile(t, dest, "data")

	// Simulate stow folding: ~/.config/foo -> repo/m/.config/foo
	mustMkdir(t, filepath.Join(home, ".config"))
	if err := os.Symlink(filepath.Join(module, ".config", "foo"), filepath.Join(home, ".config", "foo")); err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(home, ".config", "foo", "bar.conf")

	restoreFromModule(dest, orig, home, absRepo)

	if fi, err := os.Lstat(filepath.Join(home, ".config", "foo")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("~/.config/foo should be a real dir after restore (mode=%v err=%v)", fiMode(fi), err)
	}
	fi, err := os.Lstat(orig)
	if err != nil {
		t.Fatalf("orig not restored: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Error("restored file should be a regular file, not a symlink")
	}
	if data, _ := os.ReadFile(orig); string(data) != "data" {
		t.Error("content lost during restore")
	}
	if _, err := os.Lstat(dest); err == nil {
		t.Error("module should not retain the file after restore")
	}
}

func fiMode(fi os.FileInfo) any {
	if fi == nil {
		return "nil"
	}
	return fi.Mode()
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLinkResultsError(t *testing.T) {
	if err := linkResultsError(nil, nil); err != nil {
		t.Errorf("no results should be nil, got %v", err)
	}
	tasks := []tui.Task{
		{Group: "a", Title: "Stow"},
		{Group: "b", Title: "Init submodules"},
		{Group: "b", Title: "Stow"},
		{Group: "c", Title: "Stow"},
	}
	if err := linkResultsError(tasks, make([]error, len(tasks))); err != nil {
		t.Errorf("all-ok should be nil, got %v", err)
	}
	fail := errors.New("boom")
	err := linkResultsError(tasks, []error{nil, fail, nil, fail})
	if err == nil {
		t.Fatal("expected error when a module failed")
	}
	if !strings.Contains(err.Error(), "2 module(s)") || !strings.Contains(err.Error(), "b, c") {
		t.Errorf("error should count and name failed modules, got %q", err.Error())
	}
}

func TestCompatibleModules(t *testing.T) {
	mods := []config.Module{
		{Name: "x", OS: []string{"darwin"}},
		{Name: "y", OS: []string{"linux"}},
		{Name: "z"}, // no restriction
	}
	got := compatibleModules(mods, "darwin")
	if len(got) != 2 {
		t.Fatalf("expected x and z, got %v", names(got))
	}
}

func TestSyncMessage(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		want  string
	}{
		{"empty falls back to bare label", nil, "sync"},
		{"single module", []string{"zsh/.zshrc"}, "sync: zsh"},
		{"dedups files in the same top dir", []string{"zsh/.zshrc", "zsh/.zshenv"}, "sync: zsh"},
		{"groups sorted across areas",
			[]string{"zsh/.zshrc", "cmd/dotfiles/sync.go", "internal/git/git.go"},
			"sync: cmd, internal, zsh"},
		{"root-level file kept whole", []string{".gitignore", "cmd/x.go"}, "sync: .gitignore, cmd"},
	}
	for _, c := range cases {
		if got := syncMessage(c.paths); got != c.want {
			t.Errorf("%s: syncMessage(%v) = %q, want %q", c.name, c.paths, got, c.want)
		}
	}
}

func TestTopLevelGroupsOverflow(t *testing.T) {
	paths := []string{"a/x", "b/x", "c/x", "d/x", "e/x", "f/x", "g/x", "h/x"}
	got := topLevelGroups(paths)
	if len(got) != 7 { // 6 groups + overflow marker
		t.Fatalf("expected 6 groups + overflow marker, got %d: %v", len(got), got)
	}
	if got[6] != "+2 more" {
		t.Errorf("expected overflow marker %q, got %q", "+2 more", got[6])
	}
}

// TestPushSetsUpstreamOnFirstPush pins that sync's push sends a branch with
// no upstream to the repo's remote, and keeps commits local without a remote.
func TestPushSetsUpstreamOnFirstPush(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "repo")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", repo)
	git("-C", repo, "commit", "-q", "--allow-empty", "-m", "first")

	if pushed, err := push(repo, "repo", false); pushed || err != nil {
		t.Fatalf("no remote: pushed=%v err=%v, want false, nil", pushed, err)
	}

	git("init", "-q", "--bare", remote)
	git("-C", repo, "remote", "add", "origin", remote)
	if pushed, err := push(repo, "repo", false); !pushed || err != nil {
		t.Fatalf("first push: pushed=%v err=%v", pushed, err)
	}
	if !gitops.HasUpstream(repo) {
		t.Error("first push should set the upstream")
	}
	if gitops.HasUnpushed(repo) {
		t.Error("nothing should be left unpushed")
	}
}

// TestSyncRootDryRunScopesToModules pins that `sync <module> --dry-run` only
// reports changes under the selected modules, matching what a real run stages.
func TestSyncRootDryRunScopesToModules(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "first")
	for _, dir := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "alpha", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := gitops.ChangedPaths(repo, "beta"); len(got) != 0 {
		t.Errorf("ChangedPaths(beta) = %v, want none", got)
	}
	if synced, err := syncRoot(repo, []string{"beta"}, "", true); synced || err != nil {
		t.Errorf("dry run for clean module: synced=%v err=%v, want false, nil", synced, err)
	}
	if synced, err := syncRoot(repo, []string{"alpha"}, "", true); !synced || err != nil {
		t.Errorf("dry run for dirty module: synced=%v err=%v, want true, nil", synced, err)
	}
	if synced, err := syncRoot(repo, nil, "", true); !synced || err != nil {
		t.Errorf("dry run for whole repo: synced=%v err=%v, want true, nil", synced, err)
	}
	if got := gitops.ChangedPaths(repo); len(got) != 1 || got[0] != "alpha/" {
		t.Errorf("dry run should leave the tree untouched, ChangedPaths = %v", got)
	}
}

// TestSyncRootCommitsOnlySelectedModules pins that `sync <module>` leaves
// changes already staged in other modules out of its commit.
func TestSyncRootCommitsOnlySelectedModules(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// syncRoot commits through gitops, so the identity goes in the env.
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "first")
	for _, dir := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, dir, "f"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "beta/f")

	if synced, err := syncRoot(repo, []string{"alpha"}, "", false); !synced || err != nil {
		t.Fatalf("sync alpha: synced=%v err=%v", synced, err)
	}
	if got := git("show", "--name-only", "--format=", "HEAD"); got != "alpha/f" {
		t.Errorf("commit holds %q, want only alpha/f", got)
	}
	if got := git("diff", "--cached", "--name-only"); got != "beta/f" {
		t.Errorf("beta/f should stay staged, index has %q", got)
	}

	if synced, err := syncRoot(repo, nil, "", false); !synced || err != nil {
		t.Fatalf("sync all: synced=%v err=%v", synced, err)
	}
	if got := git("status", "--porcelain"); got != "" {
		t.Errorf("whole-repo sync should leave a clean tree, status: %q", got)
	}
}

// TestSyncRepoSkipsUnpopulatedSubmodule pins that sync passes over a submodule
// never checked out on this machine, whose empty folder git resolves to the
// dirty superproject.
func TestSyncRepoSkipsUnpopulatedSubmodule(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	super := filepath.Join(root, "super")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", sub)
	git("-C", sub, "commit", "-q", "--allow-empty", "-m", "first")
	git("init", "-q", super)
	git("-C", super, "submodule", "add", "-q", sub, "mod")
	git("-C", super, "commit", "-q", "-m", "add mod")
	git("-C", super, "submodule", "deinit", "-q", "-f", "mod")
	if err := os.WriteFile(filepath.Join(super, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if synced, err := syncRepo(filepath.Join(super, "mod"), "mod", "", false); synced || err != nil {
		t.Fatalf("unpopulated submodule: synced=%v err=%v, want false, nil", synced, err)
	}
	if got := gitops.StagedPaths(super); len(got) != 0 {
		t.Errorf("superproject should have nothing staged, got %v", got)
	}
}
