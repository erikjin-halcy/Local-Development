package control

// Worktrees livslängd: varje worktree har ett syfte i <repo>/Worktrees.md i Obsidian. Färdiga worktrees
// utan något osparat tas bort automatiskt, orörda i 48 timmar föreslås för borttagning. Branchen
// behålls alltid och --force används aldrig. `git worktree lock <sökväg>` skyddar en worktree.

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erikjin-halcy/Local-Development/internal/config"
	"github.com/erikjin-halcy/Local-Development/internal/state"
	"github.com/erikjin-halcy/Local-Development/internal/sysx"
)

const (
	wtQuiet = 6 * time.Hour  // så länge ska en färdig worktree ha varit orörd innan den tas bort
	wtStale = 48 * time.Hour // efter så lång tid föreslås borttagning

	wtStart, wtEnd = "<!-- devctl:worktrees:start -->", "<!-- devctl:worktrees:end -->"
	wtGuess        = " *(gissat)*"
)

// Ignorerade filer som går att skapa på nytt. Allt annat ignorerat (t.ex. .env) räknas som osparat.
var regenerable = map[string]bool{
	"node_modules": true, ".venv": true, "venv": true, "__pycache__": true, ".pytest_cache": true, ".mypy_cache": true,
	".ruff_cache": true, ".next": true, ".turbo": true, ".vite": true, ".swc": true, ".cache": true, "dist": true, "build": true,
	".build": true, "DerivedData": true, ".terraform": true, "coverage": true, "test-results": true, "playwright-report": true,
	"next-env.d.ts": true, ".DS_Store": true, ".runs": true, ".terraform.lock.hcl": true,
}

type worktreeInfo struct {
	Repo    string    `json:"repo"`
	Branch  string    `json:"branch"`
	Path    string    `json:"path"`
	Purpose string    `json:"purpose"`
	Status  string    `json:"status"`
	Touched time.Time `json:"touched"`
	Auto    bool      `json:"auto"`    // tas bort automatiskt nu
	Suggest bool      `json:"suggest"` // orörd för länge: föreslås för borttagning
	Removed bool      `json:"removed"`
}

var wtMu sync.Mutex // syfteslistan skrivs både av servern i bakgrunden och av kommandon

// usage är det som körs eller är schemalagt på datorn, för att se om en worktree används.
type usage struct{ dirs, commands, jobs string }

func readUsage() (usage, error) {
	// lsof ger felkod även när den lyckas delvis; då avgör om något alls kom tillbaka
	dirs, _ := sysx.Run(20*time.Second, "lsof", "-a", "-d", "cwd", "-Fn")
	commands, err := sysx.Run(10*time.Second, "ps", "-axww", "-o", "command=")
	if err != nil || !strings.Contains(dirs, "\nn/") {
		return usage{}, errors.New("kunde inte läsa vilka program som körs, så inget tas bort")
	}
	u := usage{dirs: dirs + "\n", commands: commands + "\n"}
	home, err := os.UserHomeDir()
	if err != nil {
		return usage{}, err
	}
	plists, err := filepath.Glob(filepath.Join(home, "Library", "LaunchAgents", "*.plist"))
	if err != nil {
		return usage{}, err
	}
	for _, p := range plists {
		b, err := os.ReadFile(p)
		if err != nil {
			return usage{}, err
		}
		u.jobs += string(b) + "\n"
	}
	return u, nil
}

// mentions svarar på om texten innehåller sökvägen eller något under den, men inte en granne som börjar likadant.
func mentions(text, path string) bool {
	for {
		i := strings.Index(text, path)
		if i < 0 {
			return false
		}
		text = text[i+len(path):]
		if text == "" || strings.ContainsRune("/ \n\t\"'<:;", rune(text[0])) {
			return true
		}
	}
}

// inspectWorktree avgör läget för en worktree med färska git-läsningar.
func inspectWorktree(cfg config.Config, r state.Repo, wt state.Worktree, u usage, now time.Time) worktreeInfo {
	in := worktreeInfo{Repo: r.Name, Branch: wt.Branch, Path: wt.Path}
	if in.Branch == "" {
		in.Branch = filepath.Base(wt.Path)
	}
	files, err := git(wt.Path, "-c", "core.quotePath=false", "status", "--porcelain", "-z", "--no-renames", "--ignored")
	if err != nil {
		in.Status = "gick inte att läsa: " + err.Error()
		return in
	}
	changes, onlyHere := 0, []string{}
	var touched time.Time
	if out, err := git(wt.Path, "log", "-1", "--format=%ct"); err == nil {
		sec, _ := strconv.ParseInt(out, 10, 64)
		touched = time.Unix(sec, 0)
	}
	later := func(p string) {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(touched) {
			touched = st.ModTime()
		}
	}
	if d, err := git(wt.Path, "rev-parse", "--absolute-git-dir"); err == nil {
		later(filepath.Join(d, "logs", "HEAD")) // inte index: den skrivs om även av git status
	}
	for _, f := range strings.Split(files, "\x00") {
		// git() trimmar utdatan, så första postens inledande blanksteg kan saknas
		code, name, ok := strings.Cut(strings.TrimLeft(f, " "), " ")
		if !ok {
			continue
		}
		name = strings.TrimLeft(name, " ")
		if code != "!!" {
			changes++
			later(filepath.Join(wt.Path, name))
		} else if !replaceable(r.Path, wt.Path, name) {
			onlyHere = append(onlyHere, name)
			later(filepath.Join(wt.Path, name))
		}
	}
	in.Touched = touched
	unpushed, pushErr := git(wt.Path, "rev-list", "--count", "HEAD", "--not", "--remotes")
	idle := now.Sub(touched)
	in.Suggest = idle > wtStale

	switch {
	case wt.Locked:
		in.Status, in.Suggest = "låst, behålls", false
	case mentions(u.jobs, wt.Path):
		in.Status, in.Suggest = "används av ett schemalagt jobb", false
	case mentions(u.dirs, wt.Path) || mentions(u.commands, wt.Path) || len(wt.Panes)+len(wt.Servers)+len(wt.Containers) > 0:
		in.Status, in.Suggest = "används just nu", false
	case changes > 0:
		in.Status = fmt.Sprintf("%d osparade filer", changes)
	case len(onlyHere) > 0:
		in.Status = "filer som bara finns här: " + strings.Join(onlyHere[:min(3, len(onlyHere))], ", ")
		if n := len(onlyHere) - 3; n > 0 {
			in.Status += fmt.Sprintf(" och %d till", n)
		}
	case pushErr != nil:
		in.Status = "gick inte att jämföra med GitHub"
	case unpushed != "0":
		in.Status = unpushed + " commits som inte finns på GitHub"
	case config.Private(cfg, r.Name):
		in.Status = "inget osparat (privat repo, tas aldrig bort automatiskt)"
	case wt.Branch == "" || wt.Branch == r.Default:
		in.Status = "inget osparat, men ingen egen branch"
	case !ownCommits(r.Path, wt.Branch):
		in.Status = "inget osparat, inget gjort här än"
	case wt.PR != nil:
		in.Status = fmt.Sprintf("inget osparat, väntar på PR #%d", wt.PR.Number)
	case idle < wtQuiet:
		in.Status = "klar, tas bort när den varit orörd i 6 timmar"
	default:
		in.Status, in.Auto, in.Suggest = "klar, tas bort automatiskt", true, false
	}
	return in
}

// ownCommits: har någon gjort en commit på branchen på den här datorn? En ny branch är inte färdig bara för att den är tom.
func ownCommits(repo, branch string) bool {
	out, err := git(repo, "reflog", "show", "--format=%gs", "refs/heads/"+branch, "--")
	return err == nil && strings.Contains("\n"+out, "\ncommit")
}

// replaceable: går den ignorerade filen att återskapa, eller finns samma fil i huvudmappen?
func replaceable(main, wt, name string) bool {
	base := filepath.Base(name)
	if regenerable[base] || strings.HasSuffix(base, ".pyc") || strings.HasSuffix(base, ".tsbuildinfo") {
		return true
	}
	st, err := os.Lstat(filepath.Join(wt, name))
	if err != nil {
		return false
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if !st.Mode().IsRegular() {
		return false
	}
	a, errA := os.ReadFile(filepath.Join(wt, name))
	if errA == nil && base == "CLAUDE.local.md" && bytes.Contains(a, []byte(localMarker)) {
		return true // skapad av devctl, som ändå skriver om den
	}
	b, errB := os.ReadFile(filepath.Join(main, name))
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// ---------- syfteslistan ----------

func worktreesPath(cfg config.Config, repo string) string {
	d := state.RepoDir(cfg, repo)
	if d == "" {
		return ""
	}
	return filepath.Join(d, "Worktrees.md")
}

var wtEntry = regexp.MustCompile("(?m)^- \\*\\*.+?\\*\\*: (.*)\n  - `([^`]+)`")

func readPurposes(text string) map[string]string {
	out := map[string]string{}
	for _, m := range wtEntry.FindAllStringSubmatch(text, -1) {
		out[m[2]] = strings.TrimSpace(m[1])
	}
	return out
}

var wtBlock = regexp.MustCompile("(?m)^- \\*\\*.+?\\*\\*: .*\n  - `([^`]+)`.*\n(?:  - .*\n)*")

// othersEntries är posterna för worktrees som finns kvar (mappen har .git) men inte är repots egna. Flera kloner med samma namn
// (t.ex. CI-körarnas) delar lista, och en klon får inte radera en annans syften.
func othersEntries(text string, infos []worktreeInfo) string {
	_, text, _ = strings.Cut(text, wtStart)
	text, _, _ = strings.Cut(text, wtEnd)
	out := ""
	for _, m := range wtBlock.FindAllStringSubmatch(text, -1) {
		if slices.ContainsFunc(infos, func(in worktreeInfo) bool { return in.Path == m[1] }) {
			continue
		}
		if _, err := os.Stat(filepath.Join(m[1], ".git")); err == nil {
			out += m[0]
		}
	}
	return out
}

func guessPurpose(r state.Repo, in worktreeInfo) string {
	s := ""
	if ownCommits(r.Path, in.Branch) {
		s, _ = git(in.Path, "log", "-1", "--format=%s")
	}
	if s == "" {
		s = strings.NewReplacer("/", " ", "-", " ", "_", " ").Replace(in.Branch)
	}
	return s + wtGuess
}

// writeWorktrees skriver om listan mellan markeringarna. Syften som redan står där behålls, även ändrade för hand;
// purposes går före. Poster försvinner när worktreen inte finns i infos och mappen saknar .git.
func writeWorktrees(cfg config.Config, r state.Repo, infos []worktreeInfo, purposes map[string]string) error {
	path := worktreesPath(cfg, r.Name)
	if path == "" {
		return nil
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // t.ex. inte nedladdad från iCloud: skriv inte över syftena
	}
	if errors.Is(err, os.ErrNotExist) && len(infos) == 0 {
		return nil
	}
	known, others := readPurposes(string(old)), othersEntries(string(old), infos)
	var b strings.Builder
	b.WriteString(wtStart + "\n")
	if len(infos) == 0 && others == "" {
		b.WriteString("Inga worktrees just nu.\n")
	}
	for i := range infos {
		in := &infos[i]
		in.Purpose = known[in.Path]
		if p := oneLine(purposes[in.Path]); p != "" {
			in.Purpose = p
		}
		if in.Purpose == "" {
			in.Purpose = oneLine(guessPurpose(r, *in))
		}
		fmt.Fprintf(&b, "- **%s**: %s\n  - `%s` · orörd sedan %s · %s\n", in.Branch, in.Purpose, in.Path, in.Touched.Format("2006-01-02 15:04"), in.Status)
		if in.Suggest {
			fmt.Fprintf(&b, "  - **Förslag: ta bort.** Orörd i mer än 48 timmar. `devctl worktree rm \"%s\"`\n", in.Path)
		}
	}
	b.WriteString(others + wtEnd)
	s := string(old)
	i, j := strings.Index(s, wtStart), strings.Index(s, wtEnd)
	var out string
	switch {
	case i >= 0 && j > i:
		out = s[:i] + b.String() + s[j+len(wtEnd):]
	case s != "":
		out = strings.TrimRight(s, "\n") + "\n\n" + b.String() + "\n"
	default:
		out = fmt.Sprintf("---\nrepo: %s\ntags: [worktrees]\n---\n# Worktrees i %s\n\nSyftet efter kolon får du ändra. Resten av listan sköter devctl.\n\n%s\n", r.Name, r.Name, b.String())
	}
	if out == s {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(out), 0o644)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// syncWorktrees läser läget för repots worktrees, tar bort de färdiga om remove är satt och skriver listan.
func (c *Controller) syncWorktrees(r state.Repo, u usage, remove bool, purposes map[string]string) ([]worktreeInfo, error) {
	wtMu.Lock()
	defer wtMu.Unlock()
	// Listan läses direkt från git: snapshoten kan sakna en worktree som nyss skapats, och då skulle syftet försvinna
	wts, err := state.ListWorktrees(r.Path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Name, err)
	}
	seen := map[string]state.Worktree{}
	for _, wt := range r.Worktrees {
		seen[wt.Path] = wt
	}
	var kept, all []worktreeInfo
	for _, wt := range wts {
		if wt.Main || wt.Missing {
			continue
		}
		s := seen[wt.Path]
		wt.Panes, wt.Servers, wt.Containers = s.Panes, s.Servers, s.Containers
		if s.Branch == wt.Branch {
			wt.PR = s.PR
		}
		in := inspectWorktree(c.cfg, r, wt, u, time.Now())
		if in.Auto && remove {
			head, _ := git(wt.Path, "rev-parse", "--short", "HEAD")
			if out, err := git(r.Path, "worktree", "remove", wt.Path); err != nil {
				in.Status = "kunde inte tas bort: " + oneLine(err.Error()+" "+out)
			} else {
				in.Removed = true
				log.Printf("worktree borttagen: %s (branch %s finns kvar på %s)", wt.Path, wt.Branch, head)
			}
		}
		if !in.Removed {
			kept = append(kept, in)
		}
		all = append(all, in)
	}
	if err := writeWorktrees(c.cfg, r, kept, purposes); err != nil {
		return all, fmt.Errorf("%s: %w", r.Name, err)
	}
	for i := range all { // syftet fylls i när listan skrivs
		for _, k := range kept {
			if k.Path == all[i].Path {
				all[i].Purpose = k.Purpose
			}
		}
	}
	return all, nil
}

// SweepWorktrees går igenom alla repon. Ett repo som fallerar stoppar inte de andra.
func (c *Controller) SweepWorktrees(remove bool) ([]worktreeInfo, error) {
	u, err := readUsage()
	if err != nil {
		return nil, err
	}
	out, errs, removed := []worktreeInfo{}, []error{}, false
	for _, r := range c.col.Snapshot().Repos {
		infos, err := c.syncWorktrees(r, u, remove, nil)
		if err != nil {
			errs = append(errs, err)
		}
		for _, in := range infos {
			removed = removed || in.Removed
		}
		out = append(out, infos...)
	}
	if removed {
		c.col.Refresh(true)
	}
	return out, errors.Join(errs...)
}

func (c *Controller) worktreeSweep(a Args) (any, error) {
	return c.SweepWorktrees(a.B("remove", false))
}

func (c *Controller) worktreePurpose(a Args) (any, error) {
	if err := a.need("path", "purpose"); err != nil {
		return nil, err
	}
	path := config.Home(a.S("path"))
	r, err := FindRepo(c.col.Snapshot(), path)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(r.Worktrees, func(wt state.Worktree) bool { return wt.Path == path && !wt.Main }) {
		return nil, fmt.Errorf("%s är ingen extra worktree", path)
	}
	p := a.S("purpose")
	if a.B("guess", false) {
		p += wtGuess
	}
	return nil, c.setPurposes(*r, map[string]string{path: p})
}

// updateWorktrees skriver listan direkt efter att en worktree skapats, tagits bort eller fått ett syfte.
// Fel loggas bara: själva worktree-ändringen har redan lyckats, och listan görs om var 10:e minut.
func (c *Controller) updateWorktrees(r state.Repo, purposes map[string]string) {
	if err := c.setPurposes(r, purposes); err != nil {
		log.Println("worktrees:", err)
	}
}

func (c *Controller) setPurposes(r state.Repo, purposes map[string]string) error {
	u, err := readUsage()
	if err != nil {
		return err
	}
	_, err = c.syncWorktrees(r, u, false, purposes)
	return err
}
