# Git contract (read-only; additive)

Go types in `../../git.go` and `../../gitwatch.go`; every JSON file here round-trips through them (`git_contract_test.go`). Errors are `{error: {type, message}}`. Git is read-only in Nas: staging, committing, branches and remotes are done from the terminal.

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
