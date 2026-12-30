package control

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/erikjin-halcy/Local-Development/internal/config"
	"github.com/erikjin-halcy/Local-Development/internal/state"
)

func TestWorktreeLifecycle(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "app")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run(root, "init", "-q", "--bare", "origin.git")
	run(root, "init", "-q", "-b", "main", "app")
	write(filepath.Join(repo, ".gitignore"), ".env\n.env.local\nnode_modules/\n.runs/\n.terraform.lock.hcl\n")
	run(repo, "add", ".")
	run(repo, "commit", "-q", "-m", "start")
	run(repo, "remote", "add", "origin", filepath.Join(root, "origin.git"))
	run(repo, "push", "-q", "origin", "main")
	write(filepath.Join(repo, ".env.local"), "samma")

	add := func(name string, commit, push bool) string {
		p := filepath.Join(root, name)
		run(repo, "worktree", "add", "-q", "-b", name, p)
		if commit {
			run(p, "commit", "-q", "--allow-empty", "-m", "gör "+name)
		}
		if push {
			run(p, "push", "-q", "origin", name)
		}
		return p
	}
	add("ny", false, false)
	write(filepath.Join(add("smutsig", true, true), "x.txt"), "x")
	add("opushad", true, false)
	write(filepath.Join(add("hemlig", true, true), ".env"), "x")
	klar := add("klar", true, true)
	write(filepath.Join(klar, ".env.local"), "samma") // finns likadan i huvudmappen
	for _, d := range []string{"node_modules", ".runs"} {
		if err := os.Mkdir(filepath.Join(klar, d), 0o755); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(klar, d, "a.js"), "x")
	}
	write(filepath.Join(klar, ".terraform.lock.hcl"), "x")
	last := add("låst", true, true)
	run(repo, "worktree", "lock", last)
	aktiv := add("aktiv", true, true)

	r := state.Repo{Name: "app", Path: repo, Default: "main"}
	u := usage{dirs: "p1\nn" + aktiv + "/src\n", commands: "vim " + klar + "-annan/x\n"}
	inspect := func(after time.Duration) map[string]worktreeInfo {
		t.Helper()
		wts, err := state.ListWorktrees(repo)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]worktreeInfo{}
		for _, wt := range wts[1:] {
			m[wt.Branch] = inspectWorktree(config.Config{}, r, wt, u, time.Now().Add(after))
		}
		return m
	}
	for name, in := range inspect(time.Hour) {
		if in.Auto || in.Suggest {
			t.Errorf("%s efter en timme: %+v", name, in)
		}
	}
	for name, in := range inspect(7 * time.Hour) {
		if in.Auto != (name == "klar") || in.Suggest {
			t.Errorf("%s efter 7 timmar: %+v", name, in)
		}
	}
	for name, in := range inspect(49 * time.Hour) {
		want := name == "ny" || name == "smutsig" || name == "opushad" || name == "hemlig"
		if in.Suggest != want || in.Auto != (name == "klar") {
			t.Errorf("%s efter 49 timmar: %+v", name, in)
		}
	}

	// Hela vägen: gammal commit och gamla filer, så att klar tas bort på riktigt
	cfg := config.Config{}
	cfg.Obsidian.Vault, cfg.Obsidian.ProjectDir = filepath.Join(root, "valv"), "10 Projekt"
	c := &Controller{cfg: cfg}
	list := func() string {
		t.Helper()
		b, err := os.ReadFile(worktreesPath(cfg, "app"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if _, err := c.syncWorktrees(r, u, false, map[string]string{klar: "Testa: kolon och `kod`"}); err != nil {
		t.Fatal(err)
	}
	if s := list(); !strings.Contains(s, "**klar**: Testa: kolon och `kod`\n") || !strings.Contains(s, "**opushad**: gör opushad *(gissat)*\n") {
		t.Fatalf("listan saknar syften:\n%s", s)
	}
	write(worktreesPath(cfg, "app"), strings.Replace(list(), "gör opushad *(gissat)*", "mitt eget syfte", 1)+"\nEgen rad\n")
	old := time.Now().Add(-10 * time.Hour)
	env := "GIT_COMMITTER_DATE=" + old.Format(time.RFC3339)
	cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--amend", "--allow-empty", "--no-edit")
	cmd.Dir, cmd.Env = klar, append(os.Environ(), env)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	run(klar, "push", "-q", "-f", "origin", "klar")
	gitDir, err := git(klar, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(gitDir, "logs", "HEAD"), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := c.syncWorktrees(r, u, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(klar); !os.IsNotExist(err) {
		t.Error("klar skulle ha tagits bort")
	}
	if _, err := git(repo, "rev-parse", "--verify", "refs/heads/klar"); err != nil {
		t.Error("branchen klar ska finnas kvar")
	}
	for _, n := range []string{"ny", "smutsig", "opushad", "hemlig", "låst", "aktiv"} {
		if _, err := os.Stat(filepath.Join(root, n)); err != nil {
			t.Errorf("%s ska finnas kvar", n)
		}
	}
	if s := list(); strings.Contains(s, "**klar**") || !strings.Contains(s, "**opushad**: mitt eget syfte\n") || !strings.Contains(s, "Egen rad") {
		t.Errorf("listan efter städning:\n%s", s)
	}

	// En annan klon med samma namn, t.ex. en CI-körares, får varken tömma eller växa listan
	run(root, "clone", "-q", "origin.git", "klon/app")
	before := list()
	for range 2 {
		if _, err := c.syncWorktrees(state.Repo{Name: "app", Path: filepath.Join(root, "klon", "app"), Default: "main"}, u, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	if s := list(); s != before {
		t.Errorf("klonen ändrade listan:\n%s", s)
	}

	// En borttagen worktree vars mapp ligger kvar med skräp ska bort ur listan
	run(repo, "worktree", "remove", "--force", filepath.Join(root, "smutsig"))
	if err := os.MkdirAll(filepath.Join(root, "smutsig", ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := c.syncWorktrees(r, u, false, nil); err != nil {
		t.Fatal(err)
	}
	if s := list(); strings.Contains(s, "**smutsig**") || !strings.Contains(s, "**opushad**") {
		t.Errorf("listan efter tom mapp:\n%s", s)
	}
}
