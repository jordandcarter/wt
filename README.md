# wt

A fast git worktree manager with fzf integration. Create, switch, and clean up
worktrees with a single command.

`wt` works in any git repository. It detects the repo from your current
directory and stores worktrees in a hidden `.wt` directory next to the repo,
grouped by repo name:

```
<parent>/
├── <repo>/                 ← main checkout (or any of its worktrees)
└── .wt/
    └── <repo>/
        ├── <branch-a>
        └── <branch-b>
```

So a repo at `~/code/my-app` keeps its worktrees under
`~/code/.wt/my-app/`. Running `wt` from the main checkout *or* from
inside any of its worktrees resolves to the same repo (via
`git worktree list`). Bare repos are not supported.

## Install

```sh
go install github.com/jordandcarter/wt@latest
```

Or build from source:

```sh
git clone https://github.com/jordandcarter/wt.git
cd wt
go build -o wt .
cp wt ~/bin/
```

Add shell integration to your rc file, **after** any tool version manager
(e.g. mise, asdf) so the Go bin is in PATH:

```sh
# zsh or bash
eval "$(mise activate zsh)"
eval "$(wt init zsh)"        # must come after mise

# fish
mise activate fish | source
wt init fish | source
```

Requires [fzf](https://github.com/junegunn/fzf) for the interactive picker.

## Usage

### Interactive picker

```sh
wt                       # fuzzy-pick from existing worktrees
```

Shows all worktrees sorted by most recent commit, with dirty indicators and
commit subjects. Select one to cd into it.

### Create or switch to a worktree

```sh
wt my-feature            # existing local/remote branch → create worktree & cd
wt my-feature -b main    # new branch from a base branch → create worktree & cd
```

If the branch already has a worktree, `wt` just switches to it.

Branch resolution order:
1. Already has a worktree anywhere → switch to it
2. Local branch exists → `git worktree add`
3. Remote tracking branch exists on origin → track and add
4. Not found → error (use `-b/--base` to create)

> Remote branches must be fetched locally first. Run `git fetch origin --prune`
> if a known remote branch isn't found.

### Other commands

```sh
wt ls                    # list all worktrees (git worktree list)
wt ls --fzf              # rich output with age, dirty state, commit subject
wt rm <branch>           # remove a worktree (cds back to main repo)
wt cleanup               # interactive multi-select cleanup
wt path <branch>         # print the worktree path
wt help                  # show help
```

### Removing a worktree

`wt rm <branch>` runs `git worktree remove`. If git refuses because the
worktree contains a submodule and the worktree itself is clean (ignoring
submodule pointer drift like `modified: vendor/foo (new commits)`), `wt`
retries once with `--force`. If there are real uncommitted changes the
remove fails and you should resolve them or use `wt cleanup` to
force-remove with a confirmation prompt.

### Interactive cleanup

```sh
wt cleanup
```

Opens an fzf multi-select picker over your worktrees, with safety hints:

- `merged` — branch is an ancestor of the default branch (`origin/HEAD`)
- `gone` — branch's upstream tracking ref has been deleted on the remote
- `dirty` — uncommitted tracked changes or untracked files
- `unmerged` — branch has commits not in the default branch
- `current` — you ran `wt cleanup` from this worktree

Safe-to-clean entries (`merged` / `gone` and not `dirty`) sort to the top.
Use tab to select multiple, enter to confirm.

For each selected worktree:

- Clean worktrees are removed via `git worktree remove`. If git refuses
  because the worktree contains a submodule, `wt` retries once with
  `--force` (safe because the dirty check already passed).
- Dirty worktrees prompt for confirmation: `<branch> is dirty.
  Force-remove and discard changes? [y/N]`. Answering `y` runs
  `git worktree remove --force`; anything else skips it.
- If the branch is `merged` or `gone`, the branch is also deleted
  (`git branch -d`).
- The shell wrapper cds you back to the main repo afterward, so you can
  safely clean up the worktree you were standing in.

## Configuration

After creating a worktree, `wt` looks for a setup script at:

```
~/.config/wt/<repo-name>/setup.sh
```

The script runs with the new worktree as the working directory. Executable
scripts use their shebang interpreter; non-executable scripts run with `sh`.
The filename stays `setup.sh` for either shell.

To use zsh functions from `.zshrc`, put `#!/bin/zsh -i` on the first line
and make the script executable:

```sh
chmod +x ~/.config/wt/my-app/setup.sh
```

The `-i` flag loads `.zshrc`, including other interactive shell initialization.
Without `-i`, zsh does not load `.zshrc`.

Example POSIX shell script:

```sh
#!/bin/sh
# ~/.config/wt/my-app/setup.sh
set -e

if [ ! -e .env ] && [ -e .env-sample ]; then
  cp .env-sample .env
  echo "copied .env-sample -> .env"
fi

if command -v mise >/dev/null 2>&1; then
  mise trust
fi

git submodule update --init --recursive
```

## How it works

- The Go binary handles worktree lifecycle and prints the target path to stdout
- A thin shell function (installed via `wt init`) captures that path and runs `cd`
- Branch names have `/` replaced with `-` for directory names; collisions with
  another existing branch (e.g. `a/b` vs `a-b`) are detected and rejected at
  create time. No further escaping is applied — git's own ref-name validation
  already forbids the characters that would be unsafe on disk (spaces, control
  chars, `~`, `^`, `:`, `?`, `*`, `[`, `\`, leading `-`/`.`, etc.), so the
  directory name stays a faithful, readable rendering of the branch.
- The fzf picker uses `--ansi` for colored output and `--with-nth` to hide
  internal path data
- Terminal width is detected dynamically to size the branch name column
- Branch names are truncated preserving ticket IDs when present
  (e.g. `dev/eng-123…worktree-cleanup`)

## Performance

`wt ls --fzf` runs three git plumbing calls per worktree concurrently:

- `git log -1` — last commit timestamp + subject
- `git diff-index --quiet HEAD --` — tracked changes
- `git ls-files --others --exclude-standard` — untracked files

All worktrees are processed in parallel goroutines, with the inner trio also
running concurrently. Plumbing is used instead of `git status --porcelain`
because the format-skipping plumbing is faster and the two halves of the
dirty check can run in parallel. Net effect on a ~13k-file monorepo with 9
worktrees: ~280ms steady state (vs ~1.7s for a naive sequential
implementation).

Trade-off: the dirty bit (`*`) doesn't recurse into submodules, so
uncommitted work *inside* a submodule won't trigger it.

If `wt ls --fzf` feels slow on your repo, the most common culprits are
loose objects and stale worktree registrations. Try:

```sh
git worktree prune
git config feature.manyFiles true   # enables index v4 and friends
git gc
```

`core.fsmonitor` and `core.untrackedCache` can help repos where untracked
file scanning dominates, but they can be a net loss for repos where
`git status` is bound by index refresh / diff-files instead.
