package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// repoDir is the main worktree of the repo containing the current working
// directory; worktreeDir is where this tool stores linked worktrees for that
// repo. Both are resolved per-invocation by resolveRepo() — see its doc for
// the layout. They are package-level vars (rather than passed around) because
// nearly every command needs them and the process is short-lived.
var (
	repoDir     string
	worktreeDir string
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printHelp()
		return 0
	}

	// Commands that don't touch git can run anywhere, so resolve the repo
	// only for the rest.
	switch args[0] {
	case "--help", "help", "-h":
		printHelp()
		return 0
	case "init":
		return initCmd(args[1:])
	}

	if err := resolveRepo(); err != nil {
		fmt.Fprintf(os.Stderr, "wt: %v\n", err)
		return 1
	}

	switch args[0] {
	case "ls", "list":
		fzf := len(args) > 1 && args[1] == "--fzf"
		return listCmd(fzf)
	case "rm", "remove":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: wt rm <branch>")
			return 1
		}
		return removeCmd(args[1])
	case "path":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: wt path <branch>")
			return 1
		}
		return pathCmd(args[1])
	case "cleanup":
		return cleanupCmd()
	default:
		return addCmd(args[0], args[1:])
	}
}

// resolveRepo populates repoDir and worktreeDir based on the current working
// directory. It must be called before any command that touches git.
//
// repoDir is the repo's MAIN worktree, resolved via `git worktree list
// --porcelain` (the first entry is always the main worktree). This works
// whether wt is invoked from the main checkout or from inside any linked
// worktree of the same repo.
//
// worktreeDir is `<parent-of-repo>/.wt/<repo-name>` — a single hidden `.wt`
// directory alongside the repo, with one sub-directory per repo so several
// repos sharing a parent don't collide. The dir is hidden so that a repo
// literally named `wt` doesn't map its worktree storage onto itself.
func resolveRepo() error {
	// Inherited Git repo-override env vars would make every `git` call below
	// target a repo other than cwd (cmd.Dir doesn't override them), so wt
	// could resolve and mutate the wrong repo. Refuse rather than guess.
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE"} {
		if os.Getenv(k) != "" {
			return fmt.Errorf("%s is set; unset it so wt resolves the repo from the current directory", k)
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}

	inside := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	inside.Dir = cwd
	if out, err := inside.Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("not inside a git worktree (run wt from within a repo)")
	}

	cmd := exec.Command("git", "worktree", "list", "--porcelain")
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git worktree list failed: %w", err)
	}

	main, bare, err := parseMainWorktree(string(out))
	if err != nil {
		return err
	}
	if bare {
		return fmt.Errorf("bare repositories are not supported")
	}

	repoDir = filepath.Clean(main)
	worktreeDir = filepath.Join(filepath.Dir(repoDir), ".wt", filepath.Base(repoDir))
	return nil
}

// parseMainWorktree extracts the main worktree path from the output of
// `git worktree list --porcelain`. The first record is always the main
// worktree; `bare` is reported so callers can reject bare repos.
func parseMainWorktree(out string) (path string, bare bool, err error) {
	lines := strings.Split(out, "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "worktree ") {
		return "", false, fmt.Errorf("could not parse git worktree list")
	}
	path = strings.TrimPrefix(lines[0], "worktree ")
	for _, line := range lines[1:] {
		if line == "" {
			break
		}
		if line == "bare" {
			bare = true
		}
	}
	if path == "" {
		return "", false, fmt.Errorf("could not find main worktree")
	}
	return path, bare, nil
}

// safeDirName converts a branch name to a filesystem-safe directory name by
// replacing path separators with dashes. No further escaping is applied: git's
// own ref-name validation already forbids the characters that would be unsafe
// on disk (spaces, control chars, `~`, `^`, `:`, `?`, `*`, `[`, `\`, leading
// `-`/`.`, etc.), so the directory name stays a readable rendering of the
// branch. Collisions (e.g. `a/b` vs `a-b`) are detected at create time in
// addCmd via collidingBranch.
func safeDirName(branch string) string {
	return strings.ReplaceAll(branch, "/", "-")
}

// collidingBranch returns the name of an existing worktree branch that maps
// to the same safeDirName as `branch`, or an empty string if none.
func collidingBranch(branch string) string {
	target := safeDirName(branch)
	cmd := exec.Command("git", "worktree", "list", "--porcelain")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "branch refs/heads/") {
			continue
		}
		b := strings.TrimPrefix(line, "branch refs/heads/")
		if b != branch && safeDirName(b) == target {
			return b
		}
	}
	return ""
}

// worktreePath returns the filesystem path for a worktree given a branch name
func worktreePath(branch string) string {
	return filepath.Join(worktreeDir, safeDirName(branch))
}

// existingWorktreeForBranch checks git's worktree list to see if a branch
// is already checked out somewhere. Returns the path if found, empty string otherwise.
func existingWorktreeForBranch(branch string) string {
	cmd := exec.Command("git", "worktree", "list", "--porcelain")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	var currentPath string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "worktree ") {
			currentPath = strings.TrimPrefix(line, "worktree ")
		}
		if strings.HasPrefix(line, "branch refs/heads/") {
			b := strings.TrimPrefix(line, "branch refs/heads/")
			if b == branch {
				return currentPath
			}
		}
	}
	return ""
}

func addCmd(branch string, extra []string) int {
	// Parse flags
	var baseBranch string
	for i := 0; i < len(extra); i++ {
		switch extra[i] {
		case "-b", "--base":
			if i+1 >= len(extra) {
				fmt.Fprintln(os.Stderr, "error: -b/--base requires a branch name")
				return 1
			}
			baseBranch = extra[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "error: unknown argument: %s\n", extra[i])
			return 1
		}
	}

	// Check if this branch already has a worktree anywhere (including
	// the main repo checkout itself — mirrors `wt` picker behavior).
	if existing := existingWorktreeForBranch(branch); existing != "" {
		if existing == repoDir {
			fmt.Fprintf(os.Stderr, "branch %s is checked out in the main repo, switching to it\n", branch)
		} else {
			fmt.Fprintf(os.Stderr, "worktree for %s already exists, switching to it\n", branch)
		}
		fmt.Println(existing)
		return 0
	}

	wtPath := worktreePath(branch)

	// Check for a directory-name collision with another existing worktree
	// (e.g. branches `a/b` and `a-b` both map to `a-b`).
	if other := collidingBranch(branch); other != "" {
		fmt.Fprintf(os.Stderr, "error: directory name %q collides with existing worktree for branch %s\n", filepath.Base(wtPath), other)
		return 1
	}

	// If the target path exists but isn't a registered worktree, error
	if _, err := os.Stat(wtPath); err == nil {
		fmt.Fprintf(os.Stderr, "error: path %s exists but is not a registered worktree for branch %s\n", wtPath, branch)
		fmt.Fprintln(os.Stderr, "remove it manually or use a different branch name")
		return 1
	}

	// Ensure parent directory exists
	if err := os.MkdirAll(worktreeDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "error: could not create worktree directory: %v\n", err)
		return 1
	}

	// Determine creation mode
	var cmd *exec.Cmd
	switch {
	case baseBranch != "":
		fmt.Fprintf(os.Stderr, "creating worktree for new branch %s from %s\n", branch, baseBranch)
		cmd = exec.Command("git", "worktree", "add", "-b", branch, wtPath, baseBranch)
	case branchExistsLocally(branch):
		fmt.Fprintf(os.Stderr, "creating worktree for local branch %s\n", branch)
		cmd = exec.Command("git", "worktree", "add", wtPath, branch)
	case branchExistsOnRemote(branch):
		fmt.Fprintf(os.Stderr, "creating worktree tracking remote branch %s\n", branch)
		cmd = exec.Command("git", "worktree", "add", wtPath, branch)
	default:
		fmt.Fprintf(os.Stderr, "error: branch %s not found locally or on origin\n", branch)
		fmt.Fprintln(os.Stderr, "use -b/--base <base> to create a new branch")
		return 1
	}
	cmd.Dir = repoDir
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "git worktree add failed: %v\n", err)
		return 1
	}

	// Run setup script from ~/.config/wt/<repo>/setup.sh if it exists
	repoName := filepath.Base(repoDir)
	home, _ := os.UserHomeDir()
	setupScript := filepath.Join(home, ".config", "wt", repoName, "setup.sh")
	if info, err := os.Stat(setupScript); err == nil {
		fmt.Fprintf(os.Stderr, "running %s...\n", setupScript)
		setupCmd := exec.Command("sh", setupScript)
		if info.Mode()&0o111 != 0 {
			setupCmd = exec.Command(setupScript)
		}
		setupCmd.Dir = wtPath
		setupCmd.Stdout = os.Stderr
		setupCmd.Stderr = os.Stderr
		if err := setupCmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: setup script failed: %v\n", err)
		}
	} else {
		fmt.Fprintln(os.Stderr, "no setup script found, skipping setup")
	}

	// Print the path on stdout for the shell wrapper to cd into
	fmt.Println(wtPath)
	return 0
}

type worktreeInfo struct {
	path     string
	branch   string
	detached bool
	ts       int64
	age      string
	subject  string
	dirty    bool
}

func listCmd(fzf bool) int {
	if !fzf {
		cmd := exec.Command("git", "worktree", "list")
		cmd.Dir = repoDir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "git worktree list failed: %v\n", err)
			return 1
		}
		return 0
	}

	// Parse worktree list
	cmd := exec.Command("git", "worktree", "list", "--porcelain")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "git worktree list failed: %v\n", err)
		return 1
	}

	var worktrees []worktreeInfo
	var current worktreeInfo
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			current = worktreeInfo{path: strings.TrimPrefix(line, "worktree ")}
		case strings.HasPrefix(line, "branch refs/heads/"):
			current.branch = strings.TrimPrefix(line, "branch refs/heads/")
		case line == "detached":
			current.detached = true
		case line == "":
			if current.path != "" {
				worktrees = append(worktrees, current)
				current = worktreeInfo{}
			}
		}
	}

	// Gather metadata for each worktree in parallel. Each worktree spawns
	// three git subprocesses concurrently:
	//   - git log -1                  (last commit ts + subject)
	//   - git diff-index --quiet HEAD (tracked changes; exit code only)
	//   - git ls-files --others       (untracked files)
	// Using plumbing rather than `git status --porcelain` is faster because it
	// skips the human-formatting layer and lets the two halves of the dirty
	// check run in parallel. Trade-off: dirty bit doesn't recurse into
	// submodules, so uncommitted work inside a submodule won't trigger `*`.
	var wg sync.WaitGroup
	for i := range worktrees {
		wg.Add(1)
		go func(wt *worktreeInfo) {
			defer wg.Done()

			var inner sync.WaitGroup
			var trackedDirty, untrackedDirty bool

			// Last commit timestamp and subject
			inner.Add(1)
			go func() {
				defer inner.Done()
				logCmd := exec.Command("git", "log", "-1", "--format=%ct\t%s")
				logCmd.Dir = wt.path
				if logOut, err := logCmd.Output(); err == nil {
					parts := strings.SplitN(strings.TrimSpace(string(logOut)), "\t", 2)
					if len(parts) == 2 {
						wt.ts, _ = strconv.ParseInt(parts[0], 10, 64)
						wt.subject = parts[1]
					}
				}
			}()

			// Tracked changes (staged + unstaged) — non-zero exit = dirty
			inner.Add(1)
			go func() {
				defer inner.Done()
				cmd := exec.Command("git", "diff-index", "--quiet", "HEAD", "--")
				cmd.Dir = wt.path
				if err := cmd.Run(); err != nil {
					trackedDirty = true
				}
			}()

			// Untracked files (respecting .gitignore)
			inner.Add(1)
			go func() {
				defer inner.Done()
				cmd := exec.Command("git", "ls-files", "--others", "--exclude-standard")
				cmd.Dir = wt.path
				if out, err := cmd.Output(); err == nil {
					untrackedDirty = len(out) > 0
				}
			}()

			inner.Wait()
			wt.age = relativeTime(wt.ts)
			wt.dirty = trackedDirty || untrackedDirty
		}(&worktrees[i])
	}
	wg.Wait()

	// Sort by most recent first
	sort.Slice(worktrees, func(i, j int) bool {
		return worktrees[i].ts > worktrees[j].ts
	})

	// Find max age width for alignment
	maxAge := 0
	for _, wt := range worktrees {
		if len(wt.age) > maxAge {
			maxAge = len(wt.age)
		}
	}

	// Dynamically size branch column based on terminal width
	// Layout: age(maxAge) + "  " + dirty(1) + "  " + branch(?) + "  " + subject(rest)
	fixedCols := maxAge + 2 + 1 + 2 + 2 // age + gaps + dirty + gaps
	width := termWidth()
	branchWidth := (width - fixedCols) / 3
	if branchWidth < 20 {
		branchWidth = 20
	}
	if branchWidth > 70 {
		branchWidth = 70
	}

	// ANSI colors
	const (
		reset  = "\033[0m"
		dim    = "\033[2m"
		yellow = "\033[33m"
		cyan   = "\033[36m"
	)

	// Output: path \t age  dirty  branch  subject
	// path is first field for shell extraction, hidden by fzf --with-nth=2..
	for _, wt := range worktrees {
		if wt.detached {
			continue
		}
		dirty := " "
		if wt.dirty {
			dirty = yellow + "*" + reset
		}
		name := wt.branch
		name = truncateBranch(name, branchWidth)
		fmt.Printf("%s\t%s%-*s%s  %s  %s%-*s%s  %s%s%s\n",
			wt.path,
			dim, maxAge, wt.age, reset,
			dirty,
			cyan, branchWidth, name, reset,
			dim, wt.subject, reset,
		)
	}
	return 0
}

func termWidth() int {
	type winsize struct {
		Row, Col, Xpixel, Ypixel uint16
	}
	var ws winsize
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, uintptr(syscall.Stderr),
		uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	if err != 0 || ws.Col == 0 {
		return 120
	}
	return int(ws.Col)
}

// truncateBranch smartly shortens a branch name to fit within max width.
// If it contains a ticket ID (e.g. "eng-123"), it preserves that prefix
// and shows the tail. Otherwise it shows beginning…end.
func truncateBranch(name string, max int) string {
	if len(name) <= max {
		return name
	}

	// Look for a ticket prefix: optional-prefix/TEAM-123-rest
	// e.g. "dev/eng-123-add-worktree-cleanup"
	parts := strings.SplitN(name, "-", 3)
	if len(parts) >= 3 {
		var prefix string
		// Check if second part looks like a ticket number (e.g. eng-123)
		if _, err := strconv.Atoi(parts[1]); err == nil {
			prefix = parts[0] + "-" + parts[1]
		} else if idx := strings.Index(parts[0], "/"); idx >= 0 {
			// Check with namespace prefix: dev/eng-123-rest
			afterSlash := parts[0][idx+1:]
			ticketParts := strings.SplitN(afterSlash+"-"+parts[1], "-", 3)
			if len(ticketParts) >= 2 {
				if _, err := strconv.Atoi(ticketParts[1]); err == nil {
					prefix = parts[0] + "-" + parts[1]
				}
			}
		}
		if prefix != "" && len(prefix)+2 < max {
			tail := max - len(prefix) - 1
			return prefix + "…" + name[len(name)-tail:]
		}
	}

	// No ticket ID found or prefix too long — show beginning…end
	half := (max - 1) / 2
	return name[:half] + "…" + name[len(name)-half:]
}

func relativeTime(ts int64) string {
	if ts == 0 {
		return "unknown"
	}
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return fmt.Sprintf("%dw ago", int(d.Hours()/24/7))
	}
}

func removeCmd(branch string) int {
	existing := existingWorktreeForBranch(branch)
	if existing == "" {
		fmt.Fprintf(os.Stderr, "no registered worktree found for branch %s\n", branch)
		return 1
	}
	if existing == repoDir {
		fmt.Fprintf(os.Stderr, "error: cannot remove the main repo worktree\n")
		return 1
	}
	// Try without --force first; if git refuses because the worktree
	// contains a submodule and the worktree (including submodule contents)
	// has no uncommitted changes beyond submodule pointer drift, retry with
	// --force.
	removed, err := runRemove(existing, false)
	if err != nil && submoduleErr(removed) && !isDirtyIgnoringSubmoduleDrift(existing) {
		fmt.Fprintf(os.Stderr, "%s contains a submodule; retrying with --force\n", branch)
		_, err = runRemove(existing, true)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "git worktree remove failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "removed worktree %s\n", branch)
	// Print main repo path on stdout so the shell wrapper cds the user
	// there. Handles the case where they ran `wt rm` from inside the
	// worktree they just removed.
	fmt.Println(repoDir)
	return 0
}

// isDirtyIgnoringSubmoduleDrift reports whether the worktree at path has any
// uncommitted changes in the superproject or inside initialized submodules,
// ignoring only unstaged submodule pointer drift (a submodule checked out at a
// different commit with a clean working tree). Fails closed if git status fails.
func isDirtyIgnoringSubmoduleDrift(path string) bool {
	cmd := exec.Command("git", "-c", "status.showUntrackedFiles=normal", "status", "--porcelain=v2", "-z", "--ignore-submodules=none")
	cmd.Dir = path
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		fields := strings.SplitN(string(entry), " ", 9)
		// Only unstaged submodule pointer drift ("1 .M SC.. ...") is ignored;
		// staged submodule updates, dirty/untracked submodule contents, and
		// all other changes count as dirty.
		if len(fields) == 9 && fields[0] == "1" && fields[1] == ".M" && fields[2] == "SC.." {
			continue
		}
		return true
	}
	return false
}

type cleanupInfo struct {
	path   string
	branch string
	// classification
	merged  bool // ancestor of origin/HEAD (default branch)
	gone    bool // upstream tracking ref deleted
	dirty   bool // uncommitted changes (tracked or untracked)
	current bool // user invoked cleanup from within this worktree
}

// cleanupCmd interactively removes worktrees, suggesting merged / gone
// branches as safe to drop. Skips the main repo. The current worktree IS
// shown — we chdir to repoDir first so git operations don't break, and
// print repoDir on stdout at the end so the shell wrapper cds the user
// back to the main repo (essential if they just removed the worktree they
// were standing in).
func cleanupCmd() int {
	// Capture cwd BEFORE chdir so we can mark the user's current worktree
	originalCwd, _ := os.Getwd()

	// Move out of any worktree so we can safely remove it
	if err := os.Chdir(repoDir); err != nil {
		fmt.Fprintf(os.Stderr, "error: could not chdir to %s: %v\n", repoDir, err)
		return 1
	}

	// Determine default branch (origin/HEAD → e.g. origin/main)
	defaultBranch := "origin/main"
	if out, err := gitCapture("rev-parse", "--abbrev-ref", "origin/HEAD"); err == nil {
		s := strings.TrimSpace(out)
		if s != "" {
			defaultBranch = s
		}
	}

	// Map of branch → upstream:track string (for [gone] detection)
	gone := map[string]bool{}
	if out, err := gitCapture("for-each-ref", "--format=%(refname:short)\t%(upstream:track)", "refs/heads/"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			parts := strings.SplitN(line, "\t", 2)
			if len(parts) == 2 && strings.Contains(parts[1], "[gone]") {
				gone[parts[0]] = true
			}
		}
	}

	// Parse worktrees
	out, err := gitCapture("worktree", "list", "--porcelain")
	if err != nil {
		fmt.Fprintf(os.Stderr, "git worktree list failed: %v\n", err)
		return 1
	}

	var candidates []*cleanupInfo
	var current cleanupInfo
	flush := func() {
		if current.path == "" {
			current = cleanupInfo{}
			return
		}
		// Skip the main repo (never removable) and detached worktrees
		// (no branch to disambiguate by).
		if current.path != repoDir && current.branch != "" {
			c := current
			candidates = append(candidates, &c)
		}
		current = cleanupInfo{}
	}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			current.path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch refs/heads/"):
			current.branch = strings.TrimPrefix(line, "branch refs/heads/")
		case line == "":
			flush()
		}
	}
	flush()

	if len(candidates) == 0 {
		fmt.Fprintln(os.Stderr, "no worktrees to clean up")
		return 0
	}

	// Mark whichever candidate matches the user's original cwd
	for _, c := range candidates {
		if originalCwd != "" && (originalCwd == c.path || strings.HasPrefix(originalCwd, c.path+string(filepath.Separator))) {
			c.current = true
			break
		}
	}

	// Classify each candidate in parallel
	var wg sync.WaitGroup
	for _, c := range candidates {
		wg.Add(1)
		go func(c *cleanupInfo) {
			defer wg.Done()
			c.gone = gone[c.branch]

			// Merged into default branch?
			mb := exec.Command("git", "merge-base", "--is-ancestor", c.branch, defaultBranch)
			mb.Dir = repoDir
			c.merged = mb.Run() == nil

			// Dirty? (tracked + untracked, in parallel)
			var inner sync.WaitGroup
			var trackedDirty, untrackedDirty bool

			inner.Add(1)
			go func() {
				defer inner.Done()
				cmd := exec.Command("git", "diff-index", "--quiet", "HEAD", "--")
				cmd.Dir = c.path
				if err := cmd.Run(); err != nil {
					trackedDirty = true
				}
			}()

			inner.Add(1)
			go func() {
				defer inner.Done()
				cmd := exec.Command("git", "ls-files", "--others", "--exclude-standard")
				cmd.Dir = c.path
				if o, err := cmd.Output(); err == nil {
					untrackedDirty = len(o) > 0
				}
			}()

			inner.Wait()
			c.dirty = trackedDirty || untrackedDirty
		}(c)
	}
	wg.Wait()

	// Sort: safest-to-clean first (merged/gone, not dirty), then unmerged-not-dirty,
	// then dirty last.
	sort.SliceStable(candidates, func(i, j int) bool {
		return cleanupRank(candidates[i]) < cleanupRank(candidates[j])
	})

	// ANSI colors
	const (
		reset  = "\033[0m"
		green  = "\033[32m"
		yellow = "\033[33m"
		red    = "\033[31m"
		dim    = "\033[2m"
	)

	// Build fzf input: TAB-separated, branch+tags rendered for display
	var input strings.Builder
	maxBranch := 0
	for _, c := range candidates {
		if len(c.branch) > maxBranch {
			maxBranch = len(c.branch)
		}
	}
	if maxBranch > 60 {
		maxBranch = 60
	}
	for _, c := range candidates {
		var tags []string
		if c.merged {
			tags = append(tags, green+"merged"+reset)
		}
		if c.gone {
			tags = append(tags, green+"gone"+reset)
		}
		if c.dirty {
			tags = append(tags, red+"dirty"+reset)
		}
		if !c.merged && !c.gone && !c.dirty {
			tags = append(tags, dim+"unmerged"+reset)
		}
		if c.current {
			tags = append(tags, yellow+"current"+reset)
		}
		display := fmt.Sprintf("%-*s  %s", maxBranch, truncateBranch(c.branch, maxBranch), strings.Join(tags, " "))
		// path \t display
		input.WriteString(c.path)
		input.WriteByte('\t')
		input.WriteString(display)
		input.WriteByte('\n')
	}

	// Run fzf -m
	header := yellow + "tab to select multiple, enter to confirm, esc to cancel" + reset
	fzf := exec.Command("fzf",
		"--ansi", "-m",
		"--height=~20", "--reverse",
		"--prompt=cleanup> ",
		"--header="+header,
		"--delimiter=\t",
		"--with-nth=2..",
	)
	fzf.Stdin = strings.NewReader(input.String())
	fzf.Stderr = os.Stderr
	picked, err := fzf.Output()
	if err != nil {
		// fzf exits non-zero on cancel; treat as no-op
		return 0
	}
	pickedLines := strings.Split(strings.TrimRight(string(picked), "\n"), "\n")
	if len(pickedLines) == 0 || (len(pickedLines) == 1 && pickedLines[0] == "") {
		return 0
	}

	// Map path → cleanupInfo so we know merged/dirty for each pick
	byPath := map[string]*cleanupInfo{}
	for _, c := range candidates {
		byPath[c.path] = c
	}

	rc := 0
	stdin := bufio.NewReader(os.Stdin)
	for _, line := range pickedLines {
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) < 1 {
			continue
		}
		path := parts[0]
		c := byPath[path]
		if c == nil {
			continue
		}

		// Dirty worktrees: confirm before force-removing
		if c.dirty {
			showDirtyChanges(path)
			fmt.Fprintf(os.Stderr, "%s is dirty. Force-remove and discard changes? [y/N] ", c.branch)
			resp, _ := stdin.ReadString('\n')
			resp = strings.TrimSpace(strings.ToLower(resp))
			if resp != "y" && resp != "yes" {
				fmt.Fprintf(os.Stderr, "skipped %s\n", c.branch)
				continue
			}
			if _, err := runRemove(path, true); err != nil {
				fmt.Fprintf(os.Stderr, "failed to remove %s: %v\n", c.branch, err)
				rc = 1
				continue
			}
			fmt.Fprintf(os.Stderr, "removed worktree for %s (forced)\n", c.branch)
		} else {
			// Clean worktree: try without force; if git refuses because of a
			// submodule and the worktree (including submodule contents) has no
			// uncommitted changes beyond submodule pointer drift, retry with
			// --force.
			removed, err := runRemove(path, false)
			if err != nil && submoduleErr(removed) && !isDirtyIgnoringSubmoduleDrift(path) {
				fmt.Fprintf(os.Stderr, "%s contains a submodule; retrying with --force\n", c.branch)
				_, err = runRemove(path, true)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "skipped %s: %v\n", c.branch, err)
				rc = 1
				continue
			}
			fmt.Fprintf(os.Stderr, "removed worktree for %s\n", c.branch)
		}

		// Delete branch if it's safe (merged or gone)
		if c.merged || c.gone {
			brCmd := exec.Command("git", "branch", "-d", c.branch)
			brCmd.Dir = repoDir
			brCmd.Stdout = os.Stderr
			brCmd.Stderr = os.Stderr
			if err := brCmd.Run(); err != nil {
				fmt.Fprintf(os.Stderr, "kept branch %s (could not delete: %v)\n", c.branch, err)
			} else {
				fmt.Fprintf(os.Stderr, "deleted branch %s\n", c.branch)
			}
		} else {
			fmt.Fprintf(os.Stderr, "kept branch %s (not merged into %s)\n", c.branch, defaultBranch)
		}
	}

	// Print main repo path on stdout so the shell wrapper cds the user
	// there. This handles the case where the user was inside a worktree
	// they just removed.
	fmt.Println(repoDir)
	return rc
}

// cleanupRank orders worktrees from safest-to-clean (lowest) to riskiest.
func cleanupRank(c *cleanupInfo) int {
	switch {
	case (c.merged || c.gone) && !c.dirty:
		return 0
	case (c.merged || c.gone) && c.dirty:
		return 1
	case !c.dirty:
		return 2
	default:
		return 3
	}
}

// gitCapture runs a git command in repoDir and returns stdout as a string.
func gitCapture(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repoDir
	out, err := cmd.Output()
	return string(out), err
}

// runRemove runs `git worktree remove [--force] <path>`, streaming git's
// output to stderr while also capturing stderr so callers can inspect it
// (e.g. to detect submodule-refusal errors). Returns the captured stderr.
func runRemove(path string, force bool) (string, error) {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, path)
	cmd := exec.Command("git", args...)
	cmd.Dir = repoDir
	cmd.Stdout = os.Stderr
	var buf bytes.Buffer
	cmd.Stderr = io.MultiWriter(os.Stderr, &buf)
	err := cmd.Run()
	return buf.String(), err
}

// submoduleErr reports whether the captured git stderr indicates the
// worktree contained a submodule (the only soft-failure we automatically
// retry with --force).
func submoduleErr(stderr string) bool {
	return strings.Contains(stderr, "submodule")
}

// showDirtyChanges prints a `git status --short` summary of the worktree
// at `path` to stderr, capped at maxDirtyLines lines. Used to give the
// user context before confirming a force-remove.
func showDirtyChanges(path string) {
	const maxDirtyLines = 10
	cmd := exec.Command("git", "status", "--short")
	cmd.Dir = path
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	shown := lines
	extra := 0
	if len(lines) > maxDirtyLines {
		shown = lines[:maxDirtyLines]
		extra = len(lines) - maxDirtyLines
	}
	for _, l := range shown {
		fmt.Fprintf(os.Stderr, "  %s\n", l)
	}
	if extra > 0 {
		fmt.Fprintf(os.Stderr, "  ... and %d more\n", extra)
	}
}

func pathCmd(branch string) int {
	existing := existingWorktreeForBranch(branch)
	if existing == "" {
		fmt.Fprintf(os.Stderr, "no registered worktree found for branch %s\n", branch)
		return 1
	}
	fmt.Println(existing)
	return 0
}

func initCmd(args []string) int {
	shell := "zsh"
	if len(args) > 0 {
		shell = args[0]
	}

	switch shell {
	case "zsh", "bash":
		_, _ = io.WriteString(os.Stdout, bashZshInit)
	case "fish":
		_, _ = io.WriteString(os.Stdout, fishInit)
	default:
		fmt.Fprintf(os.Stderr, "unsupported shell: %s (supported: zsh, bash, fish)\n", shell)
		return 1
	}
	return 0
}

func branchExistsLocally(name string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+name)
	cmd.Dir = repoDir
	return cmd.Run() == nil
}

func branchExistsOnRemote(name string) bool {
	cmd := exec.Command("git", "rev-parse", "--verify", "refs/remotes/origin/"+name)
	cmd.Dir = repoDir
	return cmd.Run() == nil
}

func printHelp() {
	fmt.Print(`wt — quick git worktree manager

usage:
  wt                           Interactive fzf picker over existing worktrees
  wt -                         Switch back to previous worktree
  wt <branch>                  Switch to worktree, or create one from an
                               existing local/remote branch
  wt <branch> -b <base>        Create new branch from <base> and a worktree
  wt ls                        List all worktrees (git worktree list)
  wt ls --fzf                  Rich list with age, dirty state, subject
  wt rm <branch>               Remove a worktree
  wt cleanup                   Interactive multi-select cleanup; suggests
                               worktrees whose branches are merged into the
                               default branch or whose upstream is gone
  wt path <branch>             Print worktree path
  wt init [shell]              Print shell integration (zsh, bash, fish)
  wt help                      Show this help

Branch resolution for ` + "`wt <branch>`" + `:
  1. If a worktree already exists for the branch, switch to it
  2. If the branch exists locally, create a worktree for it
  3. If the branch exists on origin, create a tracking worktree
  4. Otherwise error — use -b/--base <base> to create a new branch

Branch names with / have slashes replaced by - in the directory name
(e.g. feature/foo becomes feature-foo). Collisions with another existing
branch (e.g. feature-foo) are detected and rejected at create time.

Setup (add to your shell rc file):

  eval "$(wt init zsh)"        # or bash, fish

Note: ` + "`wt`" + ` (no args) and ` + "`wt -`" + ` are provided by the shell
function from ` + "`wt init`" + `, not the binary itself.
`)
}

const bashZshInit = `wt() {
  _wt_cd() {
    _WT_PREV="$PWD"
    cd "$1"
  }
  if ! command -v wt &>/dev/null; then
    echo "wt: binary not found in PATH" >&2
    return 1
  fi
  if [[ $# -eq 0 ]]; then
    local lines
    lines=$(command wt ls --fzf) || return $?
    if [[ -z "$lines" ]]; then
      echo "wt: no worktrees found" >&2
      return 0
    fi
    local pick
    pick=$(printf '%s\n' "$lines" | fzf --ansi --height=~20 --reverse --prompt="worktree> " --delimiter='\t' --with-nth=2..) || return 0
    _wt_cd "$(printf '%s' "$pick" | cut -f1)"
    return
  fi
  case "$1" in
    -)
      if [[ -n "$_WT_PREV" ]]; then
        _wt_cd "$_WT_PREV"
      else
        echo "wt: no previous worktree" >&2
        return 1
      fi
      ;;
    help|-h|--help|ls|list|path|init)
      command wt "$@"
      ;;
    *)
      local out rc=0
      out=$(command wt "$@") || rc=$?
      if [[ -d "$out" ]]; then
        _wt_cd "$out" || return $?
      elif [[ -n "$out" ]]; then
        printf '%s\n' "$out"
      fi
      return $rc
      ;;
  esac
}
`

const fishInit = `function wt
  function _wt_cd
    set -g _WT_PREV $PWD
    cd $argv[1]
  end
  if not command -q wt
    echo "wt: binary not found in PATH" >&2
    return 1
  end
  if test (count $argv) -eq 0
    set -l lines (command wt ls --fzf)
    or return $status
    if test -z "$lines"
      echo "wt: no worktrees found" >&2
      return 0
    end
    set -l pick (printf '%s\n' $lines | fzf --ansi --height=~20 --reverse --prompt="worktree> " --delimiter=\t --with-nth=2..)
    or return 0
    _wt_cd (string split \t $pick)[1]
    return
  end
  switch $argv[1]
    case -
      if set -q _WT_PREV
        _wt_cd $_WT_PREV
      else
        echo "wt: no previous worktree" >&2
        return 1
      end
    case help -h --help ls list path init
      command wt $argv
    case "*"
      set -l out (command wt $argv)
      set -l rc $status
      if test -d "$out"
        _wt_cd $out
        or return $status
      else if test -n "$out"
        echo $out
      end
      return $rc
  end
end
`
