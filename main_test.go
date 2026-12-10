package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func physicalTempDir(t *testing.T) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAddRunsSetupScript(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		mode   os.FileMode
	}{
		{"non-executable sh", "printf ready > setup-result\n", 0o644},
		{"executable sh", "#!/bin/sh\nprintf ready > setup-result\n", 0o755},
		{"interactive zsh", "#!/bin/zsh -i\nsetup_ready > setup-result\n", 0o755},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "interactive zsh" {
				if _, err := os.Stat("/bin/zsh"); os.IsNotExist(err) {
					t.Skip("/bin/zsh is not installed")
				}
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("ZDOTDIR", home)
			if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte("setup_ready() { printf ready; }\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			oldRepo, oldWorktreeDir := repoDir, worktreeDir
			t.Cleanup(func() { repoDir, worktreeDir = oldRepo, oldWorktreeDir })
			repoDir = physicalTempDir(t)
			worktreeDir = physicalTempDir(t)
			for _, args := range [][]string{
				{"init", "-b", "main"},
				{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "Initial commit"},
			} {
				cmd := exec.Command("git", args...)
				cmd.Dir = repoDir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			setupDir := filepath.Join(home, ".config", "wt", filepath.Base(repoDir))
			if err := os.MkdirAll(setupDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(setupDir, "setup.sh"), []byte(tc.script), tc.mode); err != nil {
				t.Fatal(err)
			}
			if code := addCmd("feature", []string{"-b", "main"}); code != 0 {
				t.Fatalf("addCmd returned %d", code)
			}
			out, err := os.ReadFile(filepath.Join(worktreePath("feature"), "setup-result"))
			if err != nil || string(out) != "ready" {
				t.Fatalf("setup result = %q, error = %v", out, err)
			}
		})
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

func TestRemoveCmdSubmoduleSafety(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mutate     func(t *testing.T, wtPath, subPath string)
		wantCode   int
		wantExists bool
		checkFile  string
		wantText   string
	}{
		{
			name:       "clean submodule",
			mutate:     func(t *testing.T, wtPath, subPath string) {},
			wantCode:   0,
			wantExists: false,
		},
		{
			name: "unstaged submodule pointer drift",
			mutate: func(t *testing.T, wtPath, subPath string) {
				runGit(t, subPath, "fetch")
				runGit(t, subPath, "checkout", "origin/main")
			},
			wantCode:   0,
			wantExists: false,
		},
		{
			name: "modified tracked file in submodule",
			mutate: func(t *testing.T, wtPath, subPath string) {
				if err := os.WriteFile(filepath.Join(subPath, "file.txt"), []byte("uncommitted\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:   1,
			wantExists: true,
			checkFile:  filepath.Join("vendor", "sub", "file.txt"),
			wantText:   "uncommitted\n",
		},
		{
			name: "untracked file in submodule",
			mutate: func(t *testing.T, wtPath, subPath string) {
				if err := os.WriteFile(filepath.Join(subPath, "notes.txt"), []byte("draft\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:   1,
			wantExists: true,
			checkFile:  filepath.Join("vendor", "sub", "notes.txt"),
			wantText:   "draft\n",
		},
		{
			name: "staged submodule pointer update",
			mutate: func(t *testing.T, wtPath, subPath string) {
				runGit(t, subPath, "fetch")
				runGit(t, subPath, "checkout", "origin/main")
				runGit(t, wtPath, "add", filepath.Join("vendor", "sub"))
			},
			wantCode:   1,
			wantExists: true,
		},
		{
			name: "untracked file in superproject with showUntrackedFiles=no",
			mutate: func(t *testing.T, wtPath, subPath string) {
				runGit(t, wtPath, "config", "status.showUntrackedFiles", "no")
				if err := os.WriteFile(filepath.Join(wtPath, "notes.txt"), []byte("top-level\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:   1,
			wantExists: true,
			checkFile:  "notes.txt",
			wantText:   "top-level\n",
		},
		{
			name: "untracked file in submodule with showUntrackedFiles=no",
			mutate: func(t *testing.T, wtPath, subPath string) {
				runGit(t, subPath, "config", "status.showUntrackedFiles", "no")
				if err := os.WriteFile(filepath.Join(subPath, "notes.txt"), []byte("nested\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantCode:   1,
			wantExists: true,
			checkFile:  filepath.Join("vendor", "sub", "notes.txt"),
			wantText:   "nested\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subOrigin := physicalTempDir(t)
			runGit(t, subOrigin, "init", "-b", "main")
			if err := os.WriteFile(filepath.Join(subOrigin, "file.txt"), []byte("v1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, subOrigin, "add", "file.txt")
			runGit(t, subOrigin, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "v1")

			oldRepo, oldWorktreeDir := repoDir, worktreeDir
			t.Cleanup(func() { repoDir, worktreeDir = oldRepo, oldWorktreeDir })
			repoDir = physicalTempDir(t)
			worktreeDir = physicalTempDir(t)

			runGit(t, repoDir, "init", "-b", "main")
			runGit(t, repoDir, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "vendor/sub")
			runGit(t, repoDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "add submodule")

			// Advance upstream submodule so pointer-drift cases have a new commit to check out.
			if err := os.WriteFile(filepath.Join(subOrigin, "file.txt"), []byte("v2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, subOrigin, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-am", "v2")

			wtPath := worktreePath("feature")
			runGit(t, repoDir, "worktree", "add", "-b", "feature", wtPath, "main")
			runGit(t, wtPath, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")

			tc.mutate(t, wtPath, filepath.Join(wtPath, "vendor", "sub"))

			if code := removeCmd("feature"); code != tc.wantCode {
				t.Fatalf("removeCmd returned %d, want %d", code, tc.wantCode)
			}

			_, statErr := os.Stat(wtPath)
			if tc.wantExists && statErr != nil {
				t.Fatalf("expected worktree %s to remain, stat err: %v", wtPath, statErr)
			}
			if !tc.wantExists && !os.IsNotExist(statErr) {
				t.Fatalf("expected worktree %s to be removed, stat err: %v", wtPath, statErr)
			}
			if tc.checkFile != "" {
				got, err := os.ReadFile(filepath.Join(wtPath, tc.checkFile))
				if err != nil || string(got) != tc.wantText {
					t.Fatalf("%s = %q (err %v), want %q", tc.checkFile, got, err, tc.wantText)
				}
			}
		})
	}
}

func TestShellInitRecoversDirectoryOnNonZeroExit(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}

	binDir := physicalTempDir(t)
	mainDir := physicalTempDir(t)
	deletedDir := filepath.Join(physicalTempDir(t), "removed-wt")
	if err := os.MkdirAll(deletedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Stub `wt` that removes the current directory, prints mainDir, and exits 1
	// (modeling a partial `wt cleanup` failure after deleting the current worktree).
	stub := filepath.Join(binDir, "wt")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"cleanup\" ]; then\n" +
		"  rmdir " + deletedDir + "\n" +
		"  printf '%s\\n' " + mainDir + "\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	bashCmd := exec.Command("bash", "-c", bashZshInit+"\n"+
		"cd "+deletedDir+"\n"+
		"wt cleanup\n"+
		"rc=$?\n"+
		"printf '%d\\t%s\\n' \"$rc\" \"$(pwd -P)\"\n")
	bashCmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	out, err := bashCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	want := "1\t" + mainDir
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("partial cleanup got %q, want %q", got, want)
	}

	// Normal failure with empty stdout must keep cwd and return 1.
	stayDir := physicalTempDir(t)
	failCmd := exec.Command("bash", "-c", bashZshInit+"\n"+
		"cd "+stayDir+"\n"+
		"wt nonexistent\n"+
		"rc=$?\n"+
		"printf '%d\\t%s\\n' \"$rc\" \"$(pwd -P)\"\n")
	failCmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	out, err = failCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	wantStay := "1\t" + stayDir
	if got := strings.TrimSpace(string(out)); got != wantStay {
		t.Fatalf("normal failure got %q, want %q", got, wantStay)
	}

	// Verify fishInit also saves status and cds before returning it.
	if !strings.Contains(fishInit, "set -l out (command wt $argv)\n      set -l rc $status\n      if test -d \"$out\"\n        _wt_cd $out\n        or return $status\n      else if test -n \"$out\"\n        echo $out\n      end\n      return $rc") {
		t.Fatal("fishInit does not recover directory before returning non-zero status")
	}
}
