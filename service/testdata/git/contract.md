# Git contract (additive)

Go types in `../../git.go` and `../../gitwatch.go`; every JSON file here round-trips through them (`git_contract_test.go`). Errors are `{error: {type, message}}`. The four routes below only read. Switching a branch and staging lines are under Changing a repository; committing, remotes, merging and discarding stay in the terminal.

`path` is an absolute path or `file:///` URL inside the owner's home. The repository is the nearest ancestor holding `.git` (found without starting a process). Responses use paths relative to `root`.

| Method | Path | Success | Errors |
| --- | --- | --- | --- |
| GET | `/git/status?path=` | 200 `status.json`; or 200 `{"repo": null}` (`status_no_repo.json`) when `path` is in no repository (a 404 would be logged on every poll of a plain folder) | forbidden, invalid_request, command_timeout, git_busy, internal_error |
| GET | `/git/hunks?path=&against=head` | `hunks.json`: changed ranges of a tracked file vs HEAD; untracked or clean files answer `hunks: []` | not_a_repo (404), binary_file (415), diff_too_large (413) |
| GET | `/git/diff?path=&against=head&context=3` | `diff.json`: unified diff of a tracked file vs HEAD (empty `diff` when clean or untracked) | not_a_repo, binary_file, diff_too_large |
| GET | `/git/show?path=&rev=HEAD` | `show.json`: file content at `rev` (a revision name; 1 MiB cap) | not_a_repo, not_found (not in that rev), binary_file, payload_too_large, invalid_request |

`status.files[]`: `index` and `worktree` are one of `M A D R C T U ? .` (`.` unchanged, `?`/`?` untracked, `U`/`U` unmerged); `renamed_from` for staged renames. Capped at 5000 entries (`truncated: true`); every untracked file is listed (`--untracked-files=all`, ignored files are not). `state`: `none|rebase|merge|cherry-pick|revert|bisect`. `head` is omitted before the first commit; `branch` is omitted when `detached`. `watch_partial: true` means the live watcher could not cover every directory.

Hunks: `start`/`count` are lines in the working file; `kind` is `added` (`old_count` 0), `deleted` (`count` 0: `start` is the line after which the `removed` lines were) or `modified`. `removed` keeps at most 200 old lines per hunk.

## Event

`git_changed` on `GET /events` (`event_git_changed.json`): `{type, root, at}`, sent at most once per 300 ms per repository when its working tree, index, HEAD or refs change, whoever changed them (terminal, helper, `/fs`). Not replayed: refetch status for open repositories when the stream reconnects. Watching starts with the first `/git/status` for a root and stops after 15 minutes without one.

## Changing a repository (2027-01-02)

Go types in `../../gitwrite.go`. All four are the owner's (none is in `boxRoutes`), and the two `POST`s also need `X-Dadi-By: user` on the appliance (`403 forbidden` otherwise): they change his working tree and index, as his account. A Nas without these routes answers `404` with no `error.type` of its own; a client treats that as "this box cannot" and offers neither.

| Method | Path | Success | Errors |
| --- | --- | --- | --- |
| GET | `/git/branches?path=` | `branches.json`: local and remote-tracking branches, newest commit first (`at` is Unix seconds); `current` is `""` while detached; `origin/HEAD` and other symbolic refs are left out; at most 2000 (`truncated`) | not_a_repo, git_unsupported (409), command_timeout |
| POST | `/git/switch` | body `switch_request.json` (`branch` is a `name` from `/git/branches`, `remote: true` for one of `remote[]`); 200 `switch.json` with the local branch now checked out | invalid_request (not a branch name), not_found (no such branch), **git_refused** (409: git declined, `message` is git's own words, e.g. local changes that would be overwritten), git_busy, git_unsupported, forbidden, command_timeout (90 s) |
| GET | `/git/staging?path=` | `staging.json`: `unstaged` is the unified diff (3 lines of context) of the index against the working file, `staged` of HEAD against the index; either is `""` when there is nothing; `rev` names the pair | not_a_repo, diff_too_large, git_unsupported |
| POST | `/git/stage` | body `stage_request.json`; 200 the file's new `staging.json` | **git_stale** (409: `rev` no longer names the file's diffs, or the patch does not apply exactly), invalid_request (the patch is not hunks under the diff's header), git_unsupported (409: the diff is not a plain edit of one file's text: a new, deleted, renamed or binary file, or a mode change), payload_too_large (patch over 1 MiB), forbidden |

**Switch** is `git switch`, never forced and never with `--merge`: what git refuses is passed on. A remote-tracking branch `origin/x` checks out the local branch `x`; when there is none it is created at `origin/x` and made to follow it (`branch.x.remote`, `branch.x.merge` in the repository's config). Submodules are not updated.

**Stage** applies `patch` to the index only (`git apply --cached`; with `reverse` it is taken out: `--cached --reverse`); the working file is never written. `patch` is the header of `unstaged` (or of `staged` with `reverse`), byte for byte, followed by whole or edited hunks of it with correct counts. To stage only some lines of a hunk, drop the other `+` lines and turn the other `-` lines into context; to unstage only some, drop the other `-` lines and turn the other `+` lines into context. Nas reads the two diffs again first and refuses when `rev` differs, so a patch made from an older view of the file or of the index is never applied.

**Nothing a repository says is executed.** A repository is writable by the agents' account and these routes run git as the owner, so git is never shown the repository's own config. Each request makes a private folder (mode 0700, the caller's account) and runs git with `GIT_DIR=<root>/.git`, `GIT_WORK_TREE=<root>` and `GIT_COMMON_DIR=<that folder>`. The folder holds a `config` Nas writes from an allow-list of the repository's keys, read as data with `git config --file --no-includes --list` (`core.repositoryformatversion|filemode|ignorecase|precomposeunicode|symlinks|autocrlf|eol|safecrlf|sparsecheckout|sparsecheckoutcone`, `extensions.objectformat|refstorage`, `remote.*.url|fetch`, `branch.*.remote|merge|rebase`, `user.name|email`), and links to the repository's `objects`, `refs`, `packed-refs`, `info`, `logs`, `shallow` and `reftable`. The environment carries no inherited `GIT_*`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_ATTR_NOSYSTEM=1`, `HOME` and `XDG_CONFIG_HOME` set to the private folder, `GIT_EDITOR=:`, `GIT_PAGER=cat`, `GIT_TERMINAL_PROMPT=0`; the command line adds `-c core.hooksPath=/dev/null -c core.fsmonitor=false -c submodule.recurse=false` and `--no-recurse-submodules`, `--no-ext-diff`, `--no-textconv`. So hooks (in `.git/hooks` or a configured `core.hooksPath`), `core.fsmonitor`, filters (`clean`, `smudge`, `process`: `.gitattributes` and `.git/info/attributes` may name one, but no config defines it, so the file is checked out and compared as stored), diff and merge drivers, `textconv`, the pager, the editor, credential helpers, `core.sshCommand`, aliases, `include.path` and the home's `~/.gitconfig` are never read, let alone run. `TestGitWritesRunNothingOfTheRepository` sets every one of these to leave a file, drives branches, three switches, a refused switch, staging and unstaging through the routes and finds no file, then shows the traps are live by doing the same with a plain `git`. The owner's name and address for the reflog are the only thing taken from `~/.gitconfig`, read as data (the top of his home is his alone to write).

What this costs: a repository that relies on a filter (Git LFS) gets pointer files on a switch made here, and `git lfs checkout` in a terminal fills them in; a linked worktree, a submodule's repository (`.git` is a file) and a repository with a format extension outside the list answer `409 git_unsupported`. Not defended against: the agents' account swapping a folder of the working tree for a link while git is writing files there (git checks for links before writing, not atomically).

Older clients ignore the routes. The four read routes above are unchanged: they still run as before.
