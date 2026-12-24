# Nas

Nas is the OS and infrastructure layer for dadi. It owns topology — which services exist, how they are networked and named, how they start, and how logs are collected and queried. It is the composition layer: the only place the full system is written down.

**One exported image:** `ghcr.io/dadi-os/nas` (bootc). Infra (Headscale, host Tailscale, Caddy, Loki, Alloy, control plane) is baked into that image and updates with `bootc upgrade` + reboot. The box has no desktop: a tty1 console and the `dadi` CLI for first setup. The dadi apps are for other devices only. App modules (`dwar`, `yaad`, `hath`, `ghar`, `chaavi`) stay as containers that float on `:latest`: a module release needs no commit here and no OS image, the box pulls what the module's CI published (see Updates and Pinned inputs).

## Dependencies

Nas does not call other app modules as a client for its own control plane. Its browser and terminal helpers call Dwar (`/chat/complete` for their model turns) and Chaavi (`/v1/items` and its `reveal`, `totp`, `passkey` calls for both helpers' logins, cards, identities, passports, licenses, bank accounts, passkeys and one-time codes; `/v1/secrets` for Secure Notes; one client, `service/helpers/vault`). It depends on:

- Headscale CLI on the host (device provisioning)
- Loki (`LOKI_URL`) for log query
- Host systemd / Docker Compose for stack lifecycle (`DADI_RUNTIME`)
- State directory for module env/config (`DADI_STATE_DIR`) and the dadi user's home (`DADI_HOME`)
- Host `tmux` (terminals) and `rg` (filesystem grep); appliance also needs `runuser` from util-linux and `smbpasswd` / `pdbedit` from Samba (access users)
- Host Chromium and `ffmpeg` (browsers); fonts for page text
- The browser cgroup's `memory.max` and `memory.current` (`BROWSER_CGROUP`), which decide whether another tab or workspace can wake

## Layout

```
nas/
  service/          Go control API (provision, status, logs, terminals, fs, web tree, module config)
  service/helpers   browser and terminal helpers: runner.go (terminal tasks: loop, sleep and wake, interrupt), tabruns.go (browser runs on agent tabs), journal.go (durable activity log),
                    browser/ (tools over the web tree, agent workspaces, charter.md),
                    terminal/ (tools, charter.md, doctrine/: Ankur's doctrine, the helpers' own copy)
  service/web       browser tree: workspaces (profiles, user or agent-owned), folders and typed tabs; store, persistence, expiry, /web/* handlers; `testdata/` is the frozen client contract
  logging/          Dev Alloy + Loki configs
  os/               bootc image, host units, `dadi` CLI, prod Alloy, installer
  headscale/        Headscale config templates
  relay/            vm-setup.sh for the public relay VM (box side: os/usr/bin/dadi-relay)
  docker-compose.yml
```

The box has no desktop session: a text console on tty1 and the `dadi` CLI (`os/usr/bin/dadi`). Brand SVGs for the boot splash: `os/usr/share/dadi/brand/`.

## Config vs env

Required on the control service (fail at startup if missing):

| Variable | Meaning |
| --- | --- |
| `HEADSCALE_USER` | Headscale namespace for preauth keys (not a Linux login) |
| `LOKI_URL` | Loki base URL for `GET /logs` |
| `DWAR_URL` | Dwar base URL; helpers call its `/chat/complete` |
| `CHAAVI_URL` | Chaavi base URL; the helpers read every item type through it: the terminal helper's `secret` and `vault_find`, the browser helper's `vault_*` tools |
| `TERMINAL_KILL_GRACE_SECONDS` | Positive whole seconds a shell gets, after the command that outlived its exec timeout is killed, to answer before its session is ended with every process under it |
| `BROWSER_CGROUP` | Directory of the cgroup whose `memory.max` and `memory.current` limit browsers: `/sys/fs/cgroup/dadi.slice/dadi-browsers.slice` on the appliance, `/sys/fs/cgroup` (the container's own) in Compose. Nas fails at startup if it cannot read both files (`nas.service` requires `dadi-browsers.slice`, which makes systemd create the cgroup) |
| `WEB_RTC_UDP_PORT` | UDP port of the browser's WebRTC sessions: one port, ICE-lite, bound on the addresses of the interfaces below (`40100`; Compose publishes it on `nas-service`). Nas fails at startup if it cannot bind |
| `WEB_RTC_INTERFACES` | Comma separated interfaces the WebRTC port listens on (IPv4 only): `tailscale0` on the appliance (already accepted by `nftables`; `nas.service` starts after `tailscaled`), `eth0` in Compose, where candidates carry the container address, so only clients on the Docker network can connect. Nas fails at startup if one does not exist or has no address |
| `LISTEN_ADDR` | HTTP listen address |
| `DADI_STATE_DIR` | Persistent state root (dadiOS-owned; agents cannot write it) |
| `DADI_HOME` | The dadi user's home: agents' default cwd and the SMB share. Must exist. |
| `DADI_RUNTIME` | `podman` or `compose` |
| `DADI_COMPOSE_DIR` | Required when `DADI_RUNTIME=compose` |

`.env.example` lists these and the optional `CHROMIUM_BIN`.

`POST /provision` mints `control_url` at issue time: compose uses `http://localhost:8080`; the appliance uses `https://<hostname>` from `/var/lib/dadi/relay/hostname` (Headscale `server_url` and the Caddy vhost in `caddy/headscale.caddy` are rewritten) and fails with `config_missing` until that file exists. Headscale listens on loopback only; the public path is the relay below.

Module secrets live in sibling `../dwar/.env` and `../chaavi/.env` in compose, and under `DADI_STATE_DIR/modules/{dwar,chaavi}/` on the appliance. `dadi keys set KEY` edits those files and restarts the module. Chaavi’s `CHAAVI_EMAIL` and `CHAAVI_PASSWORD` (the vault account it unlocks for the agents) are Chaavi module env — not Dwar keys. With only one account Chaavi finds the email itself. Chaavi is the vault: a Vaultwarden fork that also serves `/v1`, one container storing the encrypted vault in the `chaavi_vault` volume. Its Vaultwarden settings (`DOMAIN`, `SIGNUPS_ALLOWED`, `ROCKET_PORT`, the `pm-32009-new-item-types` client flag) are set on the container (compose `environment` / quadlet `Environment`), not the env file. Yaad/Hath/Ghar Postgres credentials are baked into `docker-compose.yml` and the podman quadlets — not user `.env` files. Nas does not invent defaults for missing Dwar or Chaavi values. Empty Chaavi keys are valid; Chaavi boots and fails the request that needs them.

The box's time zone is the one source of local time. The installer asks Fedora's GeoIP service (`geoip.fedoraproject.org/city`, what Anaconda's own geolocation uses) and installs with that zone, failing the install if the lookup fails; `/etc/localtime` keeps it, and `timedatectl set-timezone` changes it later. `dadi-seed` rewrites `DADI_STATE_DIR/timezone.env` (`TZ=<zone>`) from `/etc/localtime` on every boot, and the Hath and Yaad containers (and their migrations) load it with `EnvironmentFile=`; both refuse to start without a valid `TZ`. Compose requires `TZ` in the shell that runs it.

## Local run

Dev is **headless Compose** on a Mac — no Plasma, no Tauri, no Overmind. The module stack plus browser Thaali come up together; open `http://thaali.dadi`.

After the one-time host setup below:

```sh
docker compose up --build
# → http://thaali.dadi

docker compose down       # stop containers
docker compose down -v    # also destroy volumes
```

Tauri Thaali (mesh / provisioning work) is separate: `cd ../thaali && net/build-tailscale.sh && npm run tauri dev`.

### One-time host setup (dev Mac)

Add to `/etc/hosts`:

```
127.0.0.1  dwar.dadi yaad.dadi hath.dadi ghar.dadi chaavi.dadi nas.dadi thaali.dadi
```

Copy Dwar and Chaavi env if missing:

```sh
cp ../dwar/.env.example ../dwar/.env
cp ../chaavi/.env.example ../chaavi/.env
```

Yaad, Hath, and Ghar need no `.env` — Nas injects fixed local Postgres credentials. Chaavi still needs `../chaavi/.env` (blank `CHAAVI_*` until set with `dadi keys set` on the box, or by editing the file); compose injects its Vaultwarden settings.

Docker Desktop (or equivalent) must be running. No Overmind / tmux.

### Working on one module

Edit sibling directories (`../yaad`, …). Bind mounts + watchers pick up changes. Start a subset with `docker compose up yaad yaad-postgres` when you only need those containers. For UI-only work: `docker compose up thaali caddy nas-service …` or just `docker compose up --build` and open `http://thaali.dadi`.

## CI / CD

| Workflow | When | What |
| --- | --- | --- |
| `ci.yml` → `ci` | PR + push to `main` | Build `service` Dockerfile `--target test`; `go test` / `go vet`; reject unqualified `Image=` in quadlets |
| `ci.yml` → `nas-image` | `main` (or dispatch) after `ci`, when `os/**`, `service/**` or the workflow changed | Build/push `ghcr.io/dadi-os/nas:<sha>` |
| `ci.yml` → `nas-smoke` | after `nas-image` pushed | `os/test/mesh-smoke.sh` inside the image against the app's Tailscale (`CLIENT_TAILSCALE_VERSION`); on pass, point `:latest` (what the box upgrades from) at the sha |
| `ci.yml` → `nas-iso` | after `nas-smoke` | Build the LUKS installer ISO; publish `dadiOS-<sha>` and `dadiOS-latest` releases |

Concurrency cancels superseded runs on the same ref.

## Logging contract (source of truth)

All dadi modules emit **one JSON object per line** on stdout. Dev Alloy scrapes Docker container logs only (no Thaali file tail — browser Thaali logs stay in the browser console).

| Field | Meaning |
| --- | --- |
| `time` | RFC3339 / RFC3339Nano UTC |
| `level` | `debug` \| `info` \| `warn` \| `error` |
| `service` | `nas` \| `dwar` \| `yaad` \| `hath` \| `thaali` \| `ghar` \| `chaavi` |
| `msg` | Human message; may include `\n` for multi-line detail |
| `code` | Stable error/event code when applicable |
| `request_id` | Per-request correlation id |
| `method`, `path`, `status`, `duration_ms` | HTTP request summary (one line per request; successful `GET`s, which the desktop and agents poll, log at `debug`) |

Alloy drops non-JSON lines for app services and drops infra noise (postgres, headscale, alloy, loki, caddy, thaali Vite, …). Do not emit npm/tsx banners, uvicorn access spam, or Fastify boot chatter as the primary signal.

### Shared error codes

HTTP errors use `{ "error": { "type": "<code>", "message": "..." } }` where `type` equals the code. Infra / cross-cutting codes (reuse across modules):

| Code | Meaning |
| --- | --- |
| `config_missing` | Required env/config absent at boot |
| `upstream_unreachable` | Downstream HTTP/TCP unreachable |
| `upstream_timeout` | Downstream timed out |
| `provider_unconfigured` | Inference provider key missing (dwar) |
| `module_unhealthy` | Module health check failed |
| `provision_failed` | Device provision / Headscale key mint failed |
| `log_query_failed` | Loki query or parse failed |
| `invalid_request` | Bad client input |
| `not_found` | Unknown resource |
| `forbidden` | Write into OS / dadiOS runtime paths (see Host agent) |
| `busy` | Terminal pane already running a command / in-flight exec |
| `binary_file` | Filesystem read of a binary file (415) |
| `conflict` | FS edit matched 0 or many times; device provision name already taken |
| `file_conflict` | FS write or edit with an `if_match` that no longer names the file (409) |
| `internal_error` | Unexpected server failure |

App modules may add domain-specific codes; they should reuse the table above for overlapping failures.

## Host agent surface (terminals + filesystem)

Anonymous HTTP on `LISTEN_ADDR`. Nothing is persisted in Nas — **tmux is the registry of terminals**. Every terminal endpoint re-validates the target with tmux at call time.

### Host user

| Piece | Value |
| --- | --- |
| System user | `dadi` (home `$DADI_HOME`, `/var/home/dadi` on the appliance). `ensure-home.sh` creates the home folders that are missing (see Home layout under Filesystem); `xdg-user-dirs` (`/etc/xdg/user-dirs.defaults`) points the download folder at `~/Inbox/Downloads`, so there is no `~/Desktop`. The tty1 console autologins as `dadi` with no password (`passwd -d`; `getty@tty1.service.d/dadi-autologin.conf`). SSH `DenyUsers dadi`. Agents (tmux, Chromium) run as `dadi`. |
| SSH users | Created with `dadi users set NAME` (`POST /access/users`). Wheel + password. `dadi` cannot SSH. Installer `setup` is hidden and denied. Pubkey auth is off. |
| SMB share | `smb.service` shares `/var/home/dadi` as `[dadi]` (`/etc/samba/smb.conf`), SMB3 only, to wheel users, writing as `dadi`. Finder's `.DS_Store` files are vetoed. `POST /access/users` also sets the user's Samba password (`smbpasswd`); `DELETE` removes it. `hosts allow` admits loopback and the Tailscale ranges only, and SELinux `samba_export_all_rw` is on so the home keeps its labels. Connect over the mesh: `smb://os.dadi/dadi` (Finder, iOS Files) or `\\os.dadi\dadi` (Windows). |
| tmux socket | `/run/dadi/tmux.sock` on appliance (`tmpfiles.d`); under `$DADI_STATE_DIR/run` in Compose |
| Default cwd | `$DADI_HOME` when terminal / glob / grep omit `cwd` |

On the appliance (`DADI_RUNTIME=podman`) Nas runs as root and launches every tmux command via `runuser -u dadi --` with `-S /run/dadi/tmux.sock`. In Compose/dev the process already runs as the container user, so the user switch is skipped; the same socket flag and code path remain. On the appliance the `new-session` that starts the tmux server also runs under `systemd-run --scope --slice=dadi-terminals.slice`, so every terminal's shell and build shares that slice's memory cap, and the tmux server (and the terminals in it) now outlive a Nas restart.

| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| `GET` | `/access` | — | `{ session_user, users, tpm }` | `internal_error` |
| `POST` | `/access/users` | `{ "username", "password" }` (password 8–128 chars) | `{ status: ok, username, created }` | `invalid_request`, `forbidden` (compose), `internal_error` |
| `DELETE` | `/access/users/{username}` | — | `{ status: ok, username }` | `invalid_request`, `not_found`, `forbidden` (compose), `internal_error` |
| `GET` | `/modules/dwar/settings` | — | `{ env }` (provider keys; models and budgets are constants in Dwar's `config.py`) | `internal_error` |
| `PUT` | `/modules/dwar/settings` | `{ env }` | `{ status: ok }` (writes `.env`, restarts dwar) | `invalid_request`, `internal_error` |
| `GET` | `/modules/chaavi/settings` | — | `{ env }` (`CHAAVI_EMAIL`, `CHAAVI_PASSWORD`) | `internal_error` |
| `PUT` | `/modules/chaavi/settings` | `{ env }` | `{ status: ok }` (writes `.env`, restarts chaavi). Empty values are valid. | `invalid_request`, `internal_error` |

`tpm` is `{ present, enrolled, pcrs?, device? }` from `/var/lib/dadi/tpm.json` after `dadi-tpm-enroll`. Remote reboot: TPM unlocks LUKS, systemd starts enabled units (`nas`, mesh, tty1 autologin).

There is **no project sandbox folder**. Agents may read any absolute path. **Writes** are denied under OS and dadiOS runtime trees (symlinks resolved before the check): `/usr`, `/boot`, `/etc`, `/lib`, `/lib64`, `/bin`, `/sbin`, `/root`, `/var/lib/containers`, and all of `$DADI_STATE_DIR`. Darwin also denies `/System` and `/Library`. Terminals are not path-jailed — the FS API is the write gate; shell power is bounded by the `dadi` OS user.

### Terminals

Session names are `t<n>` for positive integers. `POST /terminals` with no `id` picks the lowest `n` absent from `tmux ls`, which is a new shell. Pass `id` (`t<n>`) to create that session when it is not already running. A closed session keeps no scrollback, so a named create is a new shell under that name. History limit is `50000`.

| Method | Path | Body / query | Success | Errors |
| --- | --- | --- | --- | --- |
| `POST` | `/terminals` | `{ "id"?: string, "cwd"?: string }` (`id` is `t<n>`; `cwd` defaults to state dir) | `{ id, cwd }` | `invalid_request`, `conflict` (409, id already running) |
| `GET` | `/terminals` | — | `[{ id, cwd, created_at, busy }]` | — |
| `POST` | `/terminals/{id}/exec` | `{ "command": string, "timeout_seconds"?: number (default 120, max 3600), "max_bytes"?: number (default 32768) }` | `{ exit_code, output, truncated, timed_out, killed, shell_ended }` | `not_found`, `busy` (409), `invalid_request` |
| `GET` | `/terminals/{id}/capture` | `?lines=N` (default 200) | `{ output }` | `not_found`, `invalid_request` |
| `POST` | `/terminals/{id}/keys` | `{ "keys": string[], "literal"?: boolean }` (`tmux send-keys`: key names such as `["C-c"]`, or with `literal` each entry typed as the text it is) | `{ sent: true }` | `not_found`, `invalid_request` |
| `DELETE` | `/terminals/{id}` | `?tree=true` also kills every process on the terminal, background jobs included | 204 | `not_found` |

`busy` is true when `#{pane_current_command}` is not the login shell, or an exec is in flight. Exec runs the command as `( eval '<command>' )`, so `cd`, `export`, `set -e`, `exit`, and `exec` stay inside that subshell and can never end the session, then appends a nonce marker, polls `capture-pane` every 200ms, and returns output between the echoed command and the marker. The command runs with stdin closed (`</dev/null`), so it cannot swallow the marker line typed after it. A command still running at its timeout is killed with its foreground process group (`timed_out: true`, `exit_code: null`, `killed: true`, logged `command_timeout`), then the shell gets `TERMINAL_KILL_GRACE_SECONDS` to print the marker; a shell that does not is ended with every process on its terminal (`shell_ended: true`, logged `shell_unresponsive`) and the id is gone, so a wedged shell never stays behind for the next exec to queue on. Work meant to outlive a timeout belongs in a background job, started from the helper's `run`. Truncation keeps head and tail with an elided-bytes note in the middle.

### Terminal tabs

A **terminal tab** (`kind: terminal`) is the box-owned record of one tmux session, made the same way an agent's `POST /terminals` makes one (so it is a `t<n>` session, listed by `GET /terminals`, and exec, capture and keys keep working on it for agents). `POST /web/workspaces/{id}/tabs` with `kind: "terminal"` starts the session and stores its id as `terminal_id`; `terminal_id` is the box's to choose and a request that names one is `invalid_request`. The shell starts in `cwd` when given (absolute or `file://`, an existing directory, else `invalid_request`), otherwise in the box home; Nas never invents a path. The create is idempotent on the client's tab id like web tabs: a repeat starts nothing. `DELETE /web/tabs/{id}` kills the session with every process under it (`/terminals/{id}?tree=true`) and then removes the record, and may be repeated on a session that is already gone; the title is renamed with `PATCH` `title`. `POST /web/tabs/{id}/close` answers `tab_not_web`: closing a terminal tab is the device's and kills nothing (see Pointer tab lifecycle).

A terminal tab keeps its **command history** in `$DADI_STATE_DIR/web/terminal-history/<tab id>`, one file per tab, never shared. The tab's shell is started with `HISTFILE` pointing at it, `HISTSIZE` and `HISTFILESIZE` 10000 and `PROMPT_COMMAND=history -a` (tmux `new-session -e`), so up-arrow and Ctrl-R see every earlier command and each command is appended as it runs; the file is keyed by the tab id, not the tmux session, so closing the tab, reconnecting a viewer, a fresh shell after the shell exited and a box reboot all resume it. Only deleting the tab, an unpinned terminal tab expiring, or deleting its workspace removes the file (and, for a workspace, ends the user's terminal sessions in it). The users' own startup files still run after these variables are set, so one that sets `HISTSIZE`, `HISTFILE` or `PROMPT_COMMAND` itself wins; with zsh the history is written only when the shell exits. Helper-owned terminals (`POST /terminals`) keep no such file.

Every 2 seconds (and at start) Nas reconciles terminal tabs with the box. A terminal tab whose tmux session vanished becomes `state: "gone"` (the tab stays, so the user sees it and closes it); a live one carries `terminal: {alive, busy, cwd}`. Live state is volatile like the browser's: published as `tab_state`, not stored, no new `rev`. A tmux session that belongs to no tab and to no helper task is never adopted or killed: it is logged once as `web_terminal_orphan` (on the second reconcile that sees it, so a session made a moment before its tab is recorded is not reported).

`GET /web/tabs/{id}/pty` is a WebSocket on the tab's session. The first binary frame replays the pane (the last 2000 lines, or the alternate screen of an editor, and the cursor), then binary frames are output. Inbound binary frames are typed input (at most 64 KiB each); inbound text frames are `{"type":"resize","cols":N,"rows":M}`, and any other text frame closes the socket with 1007. Every viewer of the tab shares one tmux client and sees the same output; the window is as large as the smallest viewer's, and a viewer that leaves re-fits it. A viewer that falls 256 chunks behind is disconnected (`web_pty_slow`); the last viewer to leave closes the tmux client. When the session ends every viewer gets `{"type":"closed","reason":"terminal_ended"}` and the socket closes. The socket carries no credentials: like every Nas route it relies on the mesh, and a request with a browser `Origin` that is not Nas's own host is refused at the upgrade. **Transport:** one `tmux -C attach-session` client per streamed tab on plain pipes. Output arrives as `%output` lines (octal-escaped), input goes in as `send-keys -H` hex, and the size is `refresh-client -C`; no pty, no new dependency, and the same tmux the agents use, so attach, detach and exit semantics are tmux's. Replay is `capture-pane -e` plus the cursor position, drawn on the client's clean screen, so it is a faithful picture of text and colour but not of terminal modes set earlier (mouse reporting, bracketed paste), and a few bytes that arrive while it is captured can appear twice.



**A helper's shell is a tab (2026-12-24).** When a terminal task wakes, Nas shows its tmux session as a `terminal` tab in the agent's system-owned workspace (made on first use, as for a browser helper), `created_by: "agent:<agent_id>"` (the task's `owner`), id `t-<task id>` (so a re-wake gives the same link), titled with the first line of the task's purpose (60 characters), with no folder; no second session is started, it shows the task's own. The task's view and its reports carry `tab` (`tab://<id>` is the link); it is omitted while the task is asleep, stopped or the browser tree is unavailable. Only the helper kit makes such a tab, through the manager (`OpenAgentTerminal`); `POST /web/workspaces/{agent workspace}/tabs` stays `403 workspace_system_owned` for every kind, and an agent workspace holds nothing but web tabs and these terminal tabs. The tab's `terminal` live state gains `helper`: the task's status (`working`, `idle`, `asking`), refreshed by the 2-second reconcile; while it is `working` the tab also carries `driving` (`{task: "task/terminal/<id>", since, instruction}`, the browser's field, not stored, published as `tab_state`), whose `task` is what `POST /tasks/terminal/{id}/interrupt` takes. It has no `expires_at`: the tab lives exactly as long as the shell, which closes one hour after the last action on the task (sleep), so the tab is removed with it; halt removes it too, forgetting a task can only follow a sleep, and Ankur closing the tab with `DELETE /web/tabs/{id}` kills the shell (the task then wakes a new one at its next steer). A Nas restart drops it like any agent tab. Tab write and removal publish `web_changed` as usual. **Rolling back the Nas image:** nothing is needed. Agent terminal tabs are never written to `tree.json` (they do not survive a restart anyway), so the previous image never meets one. The `helper` field and the task `tab` are only extra keys: an older client ignores them, and a Hath that predates `tab` simply has no link to give.

Rolling back (gone tabs): the tree stays schema 4. An older Nas (the step before this one) reads terminal tabs as before, but they would carry a `gone` state it rejects at load (`web_tree_invalid`, browser unavailable until it is repaired): before rolling back, close the gone tabs or set their `state` to `frozen` in `tree.json`. tmux sessions made for terminal tabs stay and show in `GET /terminals`.

**Older clients (BRIDGE, schema 3 shape).** Installed Thaali and Khisso builds decode `GET /web/tree` as schema 3 and cannot place a tab kind or an empty url. So the schema 4 tree is opt-in: `GET /web/tree?v=4` returns everything above; `GET /web/tree` without `v` returns `{ rev, workspaces, tabs }` with web tabs only, no `folders`, no `kind`, no `folder_id`, `order` renumbered per workspace and pinned flag (root tabs, then each folder's, in sidebar order), the same `rev`, every workspace in the same order, and an agent workspace's `live` true only while it has a web tab (a workspace holding only a terminal tab is not live to them). Decided per surface: `GET /web/tabs/{id}` and every tab write return a tab as before (extra keys are ignored by schema 3 decoders, and they cannot know a non-web id); `web_changed`, `web_deleted`, `workspace_sync_changed` and `tab_state` of web tabs are unchanged for everyone; `tab_state` of a terminal or file tab carries `kind` and is sent only on `GET /events?v=4` (an older client would otherwise act on a tab it does not have). `GET /web/agent-workspaces` serves agents and Hath, not these clients, and is unchanged. **Patch events (`GET /events?v=4` only).** A structural commit also publishes, before its `web_changed`, `tab_upsert`, `tab_remove`, `folder_upsert`, `folder_remove`, `workspace_upsert` and `workspace_remove` events (`service/web/patches.go`), computed by diffing the tree before and after the commit, so no mutation has its own call site. Each carries `rev` (the commit's), `part` and `parts` (the commit's events, in apply order) and the entity (`tab`, `folder`, `workspace`, in `?v=4` tree shape) or its `id`. Client rule: apply a patch only when it is part 1 with `rev == its rev + 1` or the next part of the commit in progress; any gap, or a `web_changed` above its rev, means refetch `GET /web/tree?v=4`. A subscriber that is 64 events behind loses events (`web_event_dropped`), which the gap rule turns into a refetch; a commit that changes more than 32 entities sends no patches. `GET /events` without `v=4` is byte-for-byte what it was.

Delete the bridge (`service/web/schema3.go`, `V4Only`, the `v` handling in `GET /web/tree` and `GET /events`, `tree_schema3.json`) when no Thaali older than the schema 4 release and no Khisso older than f28248e is in use.

### Change stream

`GET /events` is a Server-Sent Events stream that emits `{ "type": "changed", "at": <iso> }` when a task is started, steered or reports, and before and after every write to a terminal (create, close, `exec`, `keys`), so a client refetches `GET /tasks` and `GET /terminals` instead of polling them; it also carries each helper's report as a `helper_report` event (see Tasks). Browser input publishes nothing. A terminal whose working directory changes without an API call, is not announced; a client refetches on reconnect and when its window returns to view. No replay.

`GET /events` also carries the web tree's events, described under Web tree: `web_changed` `{ rev, at }` (coalesced like `changed`), `web_deleted` (a workspace went), `workspace_sync_changed` `{ id, version }` (a sync blob was written, or deleted with version 0), `tab_state`, and later `tab_prompt`, `tab_prompt_closed` and `tab_download`. They share the helper report buffer: a slow subscriber loses events (logged `web_event_dropped`) and reconciles from `GET /web/tree`.

### Web tree

**Folders and tab kinds (schema 4, 2026-12-24).** A user workspace may hold **folders**: `{ id ("f-" + 8 hex), workspace_id, name, pinned, order }`. Folders are flat (one level, no nesting) and never exist in an agent workspace (a folder is only a named group of tabs; it is not bound to a directory). A tab may sit in a folder of its own workspace (`folder_id`, absent at the root); at the top of a workspace folders and root tabs are one list: each shares one `order` space with the other kind per tier (`root:<workspace>:<pinned>`), the pinned tier above the temporary one, and `after` names a sibling of either kind; inside a folder the tabs are one list (`tabs:<workspace>:<folder>`) whatever their `pinned` flag, which there means only bookmark and expiry (pinning or unpinning a tab in a folder moves nothing, and a pinned tab that leaves a folder lands in the pinned tier); and moving a tab between folders is `PATCH /web/tabs/{id}` with `folder_id` (and `after` to position it). A tab has a `kind`: `web` (the browser model, unchanged, including `where` box or local), or the pointer kinds `file` (`path`, `view_state { scroll, cursor, mode: view|edit|diff }`), and `terminal` (`terminal_id`). The pointer kinds are box-owned by construction (no `where: "local"`), have no URL or page, never change workspace (create them where they belong) and exist in an agent workspace only as the terminal tab of a helper task (see Terminal tabs); the page routes answer `409 tab_not_web`. A file tab is a bare pointer. A terminal tab owns a tmux session: see Terminal tabs below. The `session` kind of the schema 4 draft never shipped and is refused. Deleting a folder is refused with `409 folder_not_empty` while it holds tabs: move or close them first. Deleting a workspace deletes its folders. `web_changed` announces every folder or tab change as before. Schema 4 never reached a box, so the folder `pinned` field and the shared order space changed schema 4 in place, with no bump and no bridge; a folder-less tree is unaffected. **Pointer tab lifecycle (2026-12-24).** File and terminal tabs live the same life as a web tab, with their own home. *Pinned* is a bookmark with a home: `pinned_path` (a file tab's file or folder, set to its `path` on pin) and `pinned_cwd` (a terminal tab's directory, set to the shell's current directory on pin, or given in the same request, `invalid_request` when neither is known) are set when the tab is pinned, changed only by `PATCH` (`409 tab_not_pinned` when the tab is not pinned, `invalid_request` on a tab of another kind or a value that is not an absolute path or `file://` URL, only one of `pinned_url`, `pinned_path` and `pinned_cwd` per request), cleared on unpin, carried in `tab_state`, and never changed by navigation or reports; the live `path` or shell directory may differ. A pinned tab never expires. *Expiry:* an unpinned file or terminal tab expires like a local pointer, 36 hours after `last_opened_at` (set on create; `POST /web/tabs/{id}/opened` restarts it; unpinning restarts it; the outage forward-shift covers them); `expires_at` is present on every unpinned tab but an agent's. An expiring terminal tab's shell is killed with its tab, even mid-command. *Closing* is the device's: Nas has no close for these kinds (`POST /web/tabs/{id}/close` answers `tab_not_web`), so hiding a tab changes nothing here: no path reset, the shell keeps running, and the tab keeps its drifted `path` or directory, pinned or not. *Returning home* is explicit: `PATCH /web/tabs/{id}` `{home: true}` (alone, the double-click) sets a pinned file tab's `path` back to `pinned_path` with its view state cleared (published as `tab_state`), and, for a pinned terminal tab, types `cd -- <pinned_cwd>` and Enter into the live shell **only when it is idle at a prompt**; a shell running a command or an exec is sent nothing and the answer is `409 terminal_busy` (a gone shell is `409 terminal_gone`; an unpinned tab `409 tab_not_pinned`). Nas takes no input lock, so a command started in the instant between the check and the keys can receive the text. A terminal's shell ends only by `DELETE /web/tabs/{id}` (the session and every process under it, the running command included) or by the expiry of an unpinned terminal tab (the same kill, even mid-command); there is no detached state. A terminal tab whose tmux session ended some other way (a reboot) becomes `gone` and stays, pinned or not until it expires; `POST /web/tabs/{id}/opened` on it starts a fresh shell in `pinned_cwd` when pinned, else the last directory it showed (the box home after a Nas restart) and gives it a new `terminal_id` (a structural change). Whether to ask before a `DELETE` of a tab with a running command is the client's. A helper's terminal tab keeps the agent rules (no pin, unpin, reorder, close or expiry).

**Live location of file and terminal tabs (2026-12-24).** The box holds where a file tab is now so every device opens at the same place: `PATCH /web/tabs/{id}` with `path` (the file or folder shown; shape-checked, not looked up) and/or `view_state` (`scroll`, `cursor`, `mode` of the active file, plus `open_files` (at most 50), `active` (one of them) and `expanded` (folders open in the tree, at most 200)) replaces the stored values at once, bumps no `rev` and publishes `tab_state` carrying `path`, `view_state` and `by`, the writing client's `device` (at most 64 bytes), so the writer ignores its own echo. Writes are last-write-wins in arrival order with no sequence number; a client sends them in order and debounces them. File contents are never stored. A terminal tab's live directory is the tmux pane's current path, published as `terminal.cwd` in `tab_state` by the 2-second reconcile whenever it changes; `pinned_cwd` stays home.

**Migration (BRIDGE):** a schema 3 tree is read as it is (every tab becomes `kind: web` with no folder) and rewritten as schema 4 at the first start, after the old file is copied, once and never overwritten, to `web/tree.schema3.json`. **Rolling back the Nas image:** stop Nas and restore `tree.schema3.json` over `tree.json`; folders, pointer tabs and every change since are lost. Removal step: once every appliance has run this Nas and no rollback is wanted, delete the `webOnlySchemaVersion` case in `readTree` (`service/web/persist.go`), `tree.schema3.json` and this rollback note.

Browsing is organised as workspaces, which contain tabs; there are no groups. A workspace is a Chromium profile: its own folder at `$DADI_STATE_DIR/web/profiles/<workspace id>/` (cookies, sign-ins), allocated when the workspace is created. There are two kinds. A **user workspace** is ordinary and flat: Ankur creates, renames, reorders, styles and deletes it, and nothing is deleted for being empty. An **agent workspace** is system-owned: it carries `owner: {kind: "agent", agent_id}`, Nas creates it the first time that agent browses (named after the agent, cut to 80 characters), and the user API refuses to create, change or delete it, to create a tab in it, and to favorite, pin, reorder or move a tab in or out of it (`403 workspace_system_owned`); Ankur may watch, use and close its tabs, and nothing he does there reaches a helper. The agent workspace is found by its owner (no registry file), so it survives restarts and renames. Deleting a workspace deletes its tabs and its profile folder. A delete never holds the store lock while it works: it marks the workspace as going (new tabs and moves into it answer 409 `busy`), stops its Chromium, commits the tree change in one write, and only then removes the folders. A folder that cannot be removed is logged `web_profile_orphaned` and the delete says so; at start Nas removes profile folders named like a workspace (`w-xxxxxxxx`) that no workspace owns, logging each first, and touches nothing else under `web/profiles`. The tree is `$DADI_STATE_DIR/web/tree.json` (schema version, `rev`, written through a temporary file and rename; a file that fails validation leaves the browser unavailable, logged `web_tree_invalid`; Nas never renames, truncates or overwrites it and the error names its path, for its owner to repair). One mutex guards every rule; a change that cannot be written leaves the tree as it was. `rev` rises by one per structural commit and across restarts. Tabs are records until Chromium is attached: a new user tab is `frozen`, and a user tab that was `live` when Nas stopped loads `frozen`; a new agent tab is opened at once. An unpinned user tab expires 36 hours after its last use. An agent tab lives one hour after its last use and is then closed with the popups it opened (`last_used_at`, with `expires_at` one hour on). Use is an action on the tab: a helper run's start or end (a working run holds the clock, so the sweep skips the tab while a helper works on it), or Ankur's input (a click, key or scroll; a pointer move is not), navigation, prompt answer, or opening a view of it (a stream or WebRTC session; watching it afterwards is not). Nothing else ends an agent tab but Ankur's close, the governor's eviction, a Nas restart, a crash and its agent's retirement: helpers and agents have no close; the sweep runs every minute and removes only tabs, never an agent workspace or its profile. Pinned tabs and workspaces never expire. Agent tabs are never frozen and never woken (the user API answers 403 `workspace_system_owned`); a restart removes them (they are dropped when the tree opens, logged `web_tab_expired` with the count), and so does a Chromium process that is abandoned. A popup a helper opened counts as driven while the helper works: it is neither evicted nor swept, and use of the job restarts its clock. An agent tab also carries `domain` and, while a helper works it, `driving: {task, since, instruction}`. There is no favorite tier: every tab belongs to one workspace and is pinned or not, and `favorite` and `favorites` are gone from the wire (a PATCH naming `favorite` is refused as `invalid_request`). A workspace may carry an `icon` (an emoji or a symbol name) and a `color` (one of a fixed palette); neither has a default. A tab says `where: "box"` (a page in a Chromium on the box) or `where: "local"`: a pointer to a page that runs on one of Ankur's devices, stored as url, title, icon, scroll, a short history, `last_opened_at` and the pin flag; Nas has no device awareness (no `lit_on`), never starts a Chromium for it, and answers the page routes (stream, input, rtc, snapshot, freeze, wake, navigate, close, prompts) with `409 tab_not_on_box`. A device reports its page with `PATCH /web/tabs/{id}/local`, calls `POST /web/tabs/{id}/opened` when it lights the pointer, and uploads the icon with `PUT /web/tabs/{id}/favicon`. An unpinned local tab expires 36 hours after `last_opened_at` (pinned never do); agent workspaces never hold local tabs. Each user workspace may also hold one opaque, client-encrypted sign-in sync blob (`$DADI_STATE_DIR/web/sync/<workspace id>.blob`, 0600, atomic, never logged, `workspace_sync_changed` event on each write); deleting the workspace removes it. The tree is schema 4 (see Folders and tab kinds above); an older Nas refuses a tree that holds local tabs (`/web/*` answers 503 `web_unavailable`, agents lose their browser, nothing is damaged). **Rolling back the Nas image after a local tab exists:** stop Nas, then either (a) restore `$DADI_STATE_DIR/web/tree.pre-local-tabs.json` over `tree.json` (the tree as it was before the first local tab; later changes, and every local tab, are lost) or (b) keep the current tree and strip the local tabs, `jq '.tabs |= map(select(.where!="local"))' tree.json > tree.new && mv tree.new tree.json`, which leaves the box tabs untouched (they carry none of the new fields). Sync blobs under `web/sync/` are ignored by an older Nas. Unpinned local pointers do not expire while the box is down: the sweeper stamps `web/sweep.stamp` each minute and credits any gap over 10 minutes to every pointer (`web_local_expiry_extended`); with the clock behind the stamp none is removed (`web_local_expiry_skipped`). Moving a box tab to another workspace reopens it there under a new id (`reopened: true`), signed out; moving a local tab only changes its workspace (same id, `reopened: false`). The wire contract is frozen in `service/web/testdata/` (`contract.md` and JSON fixtures that the tests round-trip); after it, fields may only be added.

| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| `GET` | `/web/tree` | `?v=4` (schema 4) | `v=4`: `{ rev, workspaces, folders, tabs }` (user workspaces first, then agent workspaces with `owner` and `live`). Without `v`: the schema 3 shape, see **Older clients** | `invalid_request` for any other `v` |
| `POST` | `/web/workspaces` | `{ name, url?, icon?, color? }` | `201` `{ workspace, tab? }` (a user workspace) | `invalid_request` |
| `PATCH` | `/web/workspaces/{id}` | `{ name?, order?, icon?, color? ("" clears), permissions? }` | workspace | `invalid_request`, `not_found`, `workspace_system_owned` |
| `DELETE` | `/web/workspaces/{id}` | — | `200` `{}` | `not_found`, `workspace_system_owned`, `internal_error` |
| `POST` | `/web/workspaces/{id}/tabs` | `{ id? (client-made, "t-" + 8 hex), kind? ("web" default, "file", "terminal"), folder_id?, url (web only), pinned?, after?, where? ("box" default, or "local", web only), title?, scroll?, history?, history_index?, path?, view_state? (file), terminal_id? (terminal) }` | `201` tab; `200` the existing tab when `id` is already that workspace's | `invalid_request`, `not_found`, `workspace_system_owned`, `tab_id_conflict` |
| `POST` | `/web/workspaces/{id}/folders` | `{ id? (client-made, "f-" + 8 hex), name, pinned?, after? (id of a root tab or folder of the folder's tier; "" first) }` | `201` folder; `200` the existing folder when `id` is already that workspace's | `invalid_request`, `not_found`, `workspace_system_owned`, `folder_id_conflict` |
| `PATCH` | `/web/folders/{id}` | `{ name?, order? (position in the tier), pinned? (moves tier: last among the pinned, first among the unpinned), after? (alternative to order) }`; a change that changes nothing commits nothing | folder | `invalid_request`, `not_found` |
| `DELETE` | `/web/folders/{id}` | — | `204`; refused while the folder holds tabs | `not_found`, `folder_not_empty` (409) |
| `GET` | `/web/agent-workspaces` | — | `{ agent_workspaces: [{ agent_id, workspace_id, live }] }`, every agent workspace | — |
| `DELETE` | `/web/agent-workspaces/{agent_id}` | — | `200` `{ removed, workspace_id? }`; Hath's call (see Agent workspaces); idempotent | `internal_error` |
| `GET` | `/web/tabs/{id}` | — | tab and `prompts[]` | `not_found` |
| `PATCH` | `/web/tabs/{id}/local` | `{ url?, title?, can_back?, can_forward?, loading?, scroll?, history?, history_index?, device? }` (local tabs) | tab; `tab_state` | `invalid_request`, `not_found`, `tab_not_local` |
| `POST` | `/web/tabs/{id}/opened` | — | tab; restarts the 36 hours of a local, file or terminal tab; opening a terminal tab whose shell is gone starts a fresh one (see Pointer tab lifecycle) | `not_found`, `tab_not_local` (a box web tab) |
| `PUT` | `/web/tabs/{id}/favicon` | raw image, `Content-Type` required, ≤ 256 KiB | tab with a new `favicon_url` | `invalid_request`, `favicon_too_large`, `tab_not_local` |
| `GET` `PUT` `DELETE` | `/web/workspaces/{id}/sync` | one opaque `application/octet-stream` blob ≤ 8 MiB; PUT needs `If-Match: <version>` or `If-None-Match: *`; version in `ETag` | blob / `SyncVersion` / `204` | `sync_not_found`, `sync_conflict` (412), `sync_precondition_required` (428), `sync_too_large` (413), `sync_unsupported_media_type` (415), `workspace_system_owned` |
| `PATCH` | `/web/tabs/{id}` | `{ pinned?, after?, workspace_id?, pinned_url?, folder_id? ("" is the workspace root), title? (file and terminal tabs only), view_state? (file tabs; replaces the whole `{ scroll?, cursor?, mode? }`, sent alone, no new `rev`, published as `tab_state` with `view_state` and stored after the flush delay like a local tab's page state) }` | `{ tab, reopened, previous_id? }` | `invalid_request`, `not_found`, `workspace_system_owned` |
| `DELETE` | `/web/tabs/{id}` | — | `204`, forced close of the page and removal | `not_found` |
| `POST` | `/web/tabs/{id}/navigate` | `{ url }` or `{ action: back\|forward\|reload\|stop }` | `204` | `invalid_request`, `not_found`, `frozen`, `tab_not_web` |
| `POST` | `/web/tabs/{id}/close` | — | `204`, or `202` tab with a `beforeunload` prompt when the page objects | `not_found` |
| `POST` | `/web/tabs/{id}/freeze` | — | tab (snapshot taken, page closed) | `not_found` |
| `POST` | `/web/tabs/{id}/wake` | — | tab (live) | `not_found`, `busy`, `profile_unavailable` |
| `GET` | `/web/tabs/{id}/snapshot` | — | `image/jpeg`, `ETag` is `snapshot_version` | `not_found` |
| `GET` | `/web/tabs/{id}/favicon` | `?v=` the version in the tab's `favicon_url` | the icon (`image/png`, `image/x-icon`, `image/svg+xml` or `image/jpeg`), `ETag`, long-lived `Cache-Control` when `v` is given | `not_found`, `favicon_not_found` |
| `POST` | `/web/tabs/{id}/prompts/{pid}` | by kind: `{ accept, text? }` (dialog, beforeunload), `{ username, password }` or `{ cancel }` (auth), `{ paths }` or `{ cancel }` (file_chooser) | `204` | `invalid_request`, `prompt_closed` |
| `POST` | `/web/tabs/{id}/rtc/offer` | `{ sdp, kbps_max?, fps_max?, width_max?, codecs?, path?: video\|datachannel }` | `200` `{ session, path, sdp, ice, data_channels, limits }` | `invalid_request`, `not_found`, `frozen`, `stream_limit`, `encoder_unavailable`, `rtc_failed` |
| `GET` | `/web/tabs/{id}/rtc/{session}` | | `200` state, ladder tier, estimate, counters and the last 32 input stage timings | `not_found` |
| `DELETE` | `/web/tabs/{id}/rtc/{session}` | | `204` | `not_found` |
| `GET` | `/web/tabs/{id}/pty` | WebSocket upgrade; `?cols=1..1000 (80)&rows=1..1000 (24)`; protocol in Terminal tabs | binary frames out are terminal output, binary frames in are input, text frames in are `{type:"resize",cols,rows}` | `not_found`, `tab_not_terminal`, `terminal_gone`, `invalid_request`, `web_unavailable` |
| `GET` | `/web/tabs/{id}/stream` | `?fps=1..30 (5)&width=320..1920 (960)&kbps=100..8000 (600)` | `video/h264`, chunked Annex B | `invalid_request`, `not_found`, `frozen`, `stream_limit`, `encoder_unavailable`, `internal_error` |
| `POST` | `/web/tabs/{id}/input` | `{ events: [...] }`, 1 to 256 | `200` `{ ack_seq }` | `invalid_request`, `not_found`, `frozen` |

`PATCH /web/workspaces/{id}` also takes `permissions`, the workspace's permission policy (name to `granted` or `denied`; unnamed permissions are denied), applied with `Browser.setPermission` to the running Chromium and again at each start. Creating a tab opens it at once.

#### Web processes

| Item | Behaviour |
| --- | --- |
| Process | One `--headless=new` Chromium per workspace on `--user-data-dir=$DADI_STATE_DIR/web/profiles/<workspace id>`, DevTools on `127.0.0.1:9400+slot` (slots 10 to 99, lowest free). Appliance: `systemd-run --scope --slice=dadi-browsers.slice --unit=dadi-browser-<slot>-<launch time>-<n>` (unique per launch, so a scope systemd has not yet released never collides) under `runuser -u dadi -- setsid`, so each workspace's memory is under `<BROWSER_CGROUP>`; Compose adds `--no-sandbox --disable-dev-shm-usage`. Chromium's stderr is returned in `profile_unavailable` (502) when a start fails (30 s wait). |
| Base flags | `--disable-gpu --disable-software-rasterizer --js-flags=--max-old-space-size=1024`, plus no component updater, background networking, sync, default apps, breakpad, phishing detection or domain reliability, and no first-run pages. |
| Lifetime | A workspace's Chromium starts with its first live tab and stops when its last live tab freezes, closes or expires. Nas start kills any Chromium left on a profile under `web/profiles/`. |
| Hub | One DevTools websocket per running workspace; one flattened session per page, taken through browser-level auto-attach (waiting for the debugger) so the user agent (HeadlessChrome removed, client hints included), 1920x1080 metrics, focus emulation, hover and pointer media, `Page` and `Network` are set before the first request. Downloads go to `$DADI_HOME/Inbox/Downloads`. Target and page events drive `tab_state`; popups become tabs after their opener with `opened_by`. |
| Tab lifecycle | create/wake: admission, start, open on the last URL (`waking` then `live`, page and inner scroll containers restored best effort). freeze: jpeg snapshot, page scroll and the offsets of up to 20 scrolled containers (found by their child-index path from the document element, so a page rebuilt differently loses them) saved under `web/snapshots/`, `Target.closeTarget`, `snapshot_version` +1. close: `Page.close` (beforeunload raises a prompt); forced close, freeze, expiry and delete use `Target.closeTarget`. A page that does not close in 5 s restarts the workspace's Chromium after its other tabs are frozen. Chromium dying turns its live tabs `crashed` (`process_exit`); a renderer crash is `crashed` with `oom` or `process_exit`. A crashed tab that someone was streaming keeps that stream's last frame as its snapshot (masked like any snapshot, `snapshot_version` +1); one that was not streamed keeps the snapshot of its last freeze, if any. Nas restart loads live tabs frozen; SIGTERM freezes them first. |
| Governor | Memory is the working set: `memory.current` minus `inactive_file` from `memory.stat` of `BROWSER_CGROUP`, against the lower of `memory.high` and `memory.max` (a missing key is an error, not zero; these cgroup keys are documented kernel behaviour, not yet read back on the Dadi box). Admission needs `tabReserve` 150 MiB (plus `profileBase` 350 MiB when a Chromium must start) under the lower of the slice's `memory.high` and `memory.max`, and at most 8 running workspaces. When short: freeze the least recently used user tab that is not viewed and not being woken; then stop workspaces with no live tab; then close the least recently used agent tab no helper is working (logged `web_tab_evicted`); then `busy` (409, `browser is full`), which only happens when every agent tab is working. A 5 s watcher freezes one tab per tick above 90 % of the limit. |
| Favicons | The box fetches each live tab's icon, never the client: the page's declared `<link rel=icon>` (a `data:` URL is decoded in place), else `/favicon.ico` of its origin once the page has loaded without declaring one, through the tab's own session (`Network.loadNetworkResource` on the page's frame, so its cookies and proxy apply). An icon at a private, loopback, link-local or tailnet address is refused (`web_favicon_blocked`) unless the tab's page is on that host; a redirect Chromium follows after the check is not re-checked. Only png, ico, svg and jpeg up to 256 KiB are kept, in `web/favicons/` (16 MiB, least recently used evicted), named by the hash of the icon's address; `favicon_url` is `/web/tabs/{id}/favicon?v=<that hash>` and is set once the icon is cached and cleared when the new page's icon cannot be had. Transient failures are retried 3 times with 1 s and 4 s backoff; the final failure is logged `web_favicon_failed` and not retried for 5 minutes. A cached icon is refetched after 24 hours. Frozen and crashed tabs keep their icon. |
| Delete | Deleting a workspace stops its Chromium, then removes its snapshots and folder; a Chromium that will not stop stops the delete. Cached favicons are not tied to a workspace and age out by the cache's cap. |
| Config | `BROWSER_CGROUP` (as above, read at start; `CHROMIUM_BIN` for the binary). No new variables. |
| Log codes | `web_profile_started`, `web_profile_stopped`, `web_profile_crashed`, `web_profile_restarted`, `web_leftover_killed`, `web_tab_frozen`, `web_memory_reclaimed`, `web_snapshot_failed`, `web_tab_wake_failed`, `web_favicon_failed`, `web_favicon_blocked`. |

#### Web streams and input

| Item | Behaviour |
| --- | --- |
| Capture | A tab is captured only while someone watches its stream: `Page.startScreencast` (jpeg, quality 80, at the viewport times its dpr) on the hub's kept session, so Chromium sends a frame only when pixels change and a still page costs nothing. A frame is acknowledged once the encoder has taken it; one that arrives before the last was taken replaces it and is acknowledged at once, so Chromium drops frames under load. The last frame stays cached for the encoder's restart seed, snapshots and `GET /web/tabs/{id}/snapshot?live=1`. |
| Encoder | One `ffmpeg` per streamed tab reads the frames from stdin (as `mpjpeg` parts, because ffmpeg's plain JPEG reader holds each frame until the next arrives) and writes constrained-baseline Annex B with an access unit delimiter before every frame and a keyframe at least every 2 s (`-g` at the stream's rate and `-force_key_frames` on the clock, since a still page sends few frames). `/stream` moves each frame's delimiter to its end, so a viewer knows a frame is whole when its last byte arrives. It is chosen once at start by encoding one real frame through the same command line with each candidate in order: `libopenh264` (the box), `libx264`, `h264_videotoolbox` (a development Mac). Logged `web_encoder_selected` or `web_encoder_failed`; with none, `/stream` answers `encoder_unavailable` (503) and everything else works. `ffmpeg` must be on the PATH. |
| Sharing | Viewers of one tab share one capture and one encoder, run at the lowest `fps`, `width` and `kbps` among them. A new viewer or a changed minimum restarts the encoder (at most every 250 ms) from the cached frame, so the first output is a keyframe; the old encoder finishes its frame first, so the byte stream stays on access unit boundaries. A viewer more than 256 chunks behind is dropped (`web_stream_slow`) and reconnects. |
| Flushing | A client decoder sees a frame only when the next access unit delimiter arrives, so after each changed frame the same picture is fed once more at once (a few hundred bytes), and a still page re-feeds every 2 s. Phase 5's RTC path does not need this. |
| Limits | `MaxStreamedTabs` = 2 tabs streamed at once, otherwise `stream_limit` (429); another viewer of a streamed tab is free. A streamed tab is not frozen by the governor. A tab that freezes or closes ends its stream. |
| Input | Events are replayed in order on the tab's kept session as one batch of protocol commands, with no target listing and no new connection. One write mutex per tab; a move that finds it taken waits in a one-event slot, newer moves replacing it. Input on an agent tab counts as use of it, which restarts its hour; it never reaches a helper. Every tab keeps the browser default viewport (1920 wide); there is no viewport API. Keys are `Input.dispatchKeyEvent`, `text` is `Input.insertText`, `composition` is `Input.imeSetComposition`. |
| Meta | `tab_meta` on `GET /events` while a tab has a viewer: cursor, scroll, scale, viewport (the tab's own size), last input `seq` applied, frame counter, at most every 100 ms. The cursor comes from a script in an isolated world of each page (`Page.addScriptToEvaluateOnNewDocument` and `Runtime.addBinding`), reporting only on change. It needs the page's Runtime domain enabled, which happens when a tab is first streamed and is left on. |
| Prompts | `Fetch` is enabled on each page for HTTP authentication (`handleAuthRequests`) with one pattern, documents at the request stage, each continued at once, because Chromium raises a challenge only for a request a pattern matched. `Page.setInterceptFileChooserDialog` is always on. |
| Stages | The first discrete event of a batch is followed through the stream and logged `web_input_stages` with `dispatched_ms`, `frame_ms`, `fed_ms`, `encoded_ms` and `first_byte_ms`, each since the request arrived: written to Chromium, first screencast frame after it, picture handed to ffmpeg, first output of that access unit seen, first byte flushed to the first viewer. The client's click-to-photon adds its own network, decode and paint on top. |
| Masking | A snapshot passes through a `Masker` before it is stored (`ManagerConfig.Masker`; none stores the picture as it is). A masker error stores nothing. |
| Config | `ManagerConfig.FFmpeg`, `Encoder`, `MaxStreams`, `Masker`, `Driver`, `ResolveFile` (file chooser answers: Nas passes its home-folder path resolver). No environment variables. |
| Log codes | `web_encoder_selected`, `web_encoder_failed`, `web_stream_started`, `web_stream_failed`, `web_stream_slow`, `web_input_stages`. |

#### Web WebRTC (Phase 5)

| Item | Behaviour |
| --- | --- |
| Signalling | Plain HTTP, no trickle. The server is ICE-lite on one UDP port (`WEB_RTC_UDP_PORT`) with fixed host candidates on `WEB_RTC_INTERFACES`, listed in the answer; pion/webrtc v4 (pinned to v4.2.4, the last release whose dependencies keep `go 1.23`, which the `golang:1.23-bookworm` builders need). The wire contract is `service/web/testdata/contract.md`. |
| Paths | `video`: the tab's encoder output as an RTP H.264 track (constrained baseline, packetization-mode 1, SPS/PPS in band before every keyframe), NACK, transport-wide congestion control, PLI/FIR answered with an encoder restart seeded from the cached frame. `datachannel`: the same access units on the ordered, `maxRetransmits` 0 `video` channel with an 18-byte header (see contract), for a WebCodecs decoder. Both share the tab's one encoder with `/stream`. |
| Channels | `input` (reliable), `move` (unreliable, newest wins), `meta` (server to client: `frame` with `ack_seq`, `cursor`, `ready`, `error`, `closed`), pre-negotiated at ids 0, 1, 2 (`video` 3). Input goes through `Manager.Input`, so coalescing and the one-pending-move slot are the REST route's. |
| Ladder | Three tiers under the viewer's ceilings (100 %, 50 % at 3/4 width, 25 % at 1/2), driven by the congestion controller's estimate (`video`) or by drops on the video channel (`datachannel`); down at once, up after 6 s of headroom. A step restarts the encoder. |
| Limits | 4 sessions per tab; a session is a viewer of the tab's stream, so `MaxStreamedTabs` applies (`stream_limit`). |
| Teardown | A session ends on `DELETE`, ICE failure, a viewer too slow, the encoder failing, Nas shutdown, or the tab freezing, crashing or closing; the last cases send `closed` with the reason on `meta` first. Viewer, peer connection, goroutines and, with the last viewer, ffmpeg and the screencast are released. |
| Stages | Per input of a session: `GET .../rtc/{session}` `inputs` and the `web_input_stages` log (with `session`): written to Chromium, first frame, fed, encoded, first RTP packet or video message out, plus `received_at` and the client's `client_ts`. |
| Config | `WEB_RTC_UDP_PORT`, `WEB_RTC_INTERFACES` (required). |
| Log codes | `web_rtc_session` (events `offered`, `state`, `tier`, `closed`, `input_refused`, `media_failed`), `rtc_failed`. |

Measuring click-to-photon: `go run ./cmd/rtcprobe -nas http://127.0.0.1:8092 -path video|datachannel -loopback` (from `service/`) connects as a pion client, opens a page that repaints on every press in a workspace of its own, clicks 20 times and prints p50, p95 and max of uplink, each server stage, downlink, transit and total; `-tab` measures an existing tab and `-url` another page. Uplink and downlink assume one clock; transit and total do not. `TestRealRTCClickToPhoton` (set `CHROMIUM_BIN`) runs it against a real Chromium.

Tests: the store tests cover pins (ordering, expiry exemption, moves, `rev`), the retired favorites (a tree that still has them loads, is backed up and rewritten without them, once; `favorite` is refused) and workspace identity; fake-DevTools tests cover favicon fetch, cache, ETag, backoff and the private-address rule, crash snapshots, capture and acknowledgement, encoder selection, input order and coalescing, prompts and stream teardown against a fake ffmpeg; `TestRealStreamAndInput` (set `CHROMIUM_BIN`, needs `ffmpeg` with an encoder) drives a real Chromium and ffmpeg and logs the stage timings.

Tree log codes: `web_tree_loaded`, `web_tree_invalid`, `web_tree_write_failed`, `web_tab_expired`, `web_workspace_deleted`, `web_agent_workspace_removed`, `web_agent_owners_adopted`, `web_tree_migrated`, `web_event_dropped`. The domain error codes reserved for the later phases (`frozen`, `prompt_closed`, `profile_unavailable`, `encoder_unavailable`, `rtc_failed`) are fixed in `service/web/testdata/errors.json`. The web tree needs no configuration beyond `DADI_STATE_DIR`.

### Filesystem

Paths must be absolute. On the appliance every `/fs/*` call runs with `dadi`'s filesystem uid and gid (a locked thread with `setfsuid`/`setfsgid`), so it reads and writes only what `dadi` may, and files and parent directories it creates belong to `dadi`, as from an agent terminal; a permission error is `forbidden` (403) with the OS message. Writes/edits also fail with `forbidden` on protected prefixes above.

| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| `POST` | `/fs/read` | `{ path, offset?: number (1-based), limit?: number (default 500), max_bytes?: number (default 65536) }` | `{ etag, content, total_lines, truncated }` (`N\tline`) | `not_found`, `forbidden`, `binary_file` (415), `invalid_request` |
| `POST` | `/fs/read_bytes` | `{ path, max_bytes: number }` | `{ data (base64), size_bytes }`, the whole file of any kind | `not_found`, `forbidden`, `invalid_request` (also a file over `max_bytes`, which is never cut short) |
| `POST` | `/fs/write` | `{ path, content }` for text, or `{ path, data (base64) }` for any bytes, not both (creates parents); `if_match?` | `{ bytes, etag }` | `forbidden`, `invalid_request`, `file_conflict` (409) |
| `POST` | `/fs/edit` | `{ path, old_string, new_string, if_match? }` (exactly one match) | `{ replaced: true, etag }` | `forbidden`, `not_found`, `conflict` (409), `file_conflict` (409) |
| `POST` | `/fs/glob` | `{ pattern, cwd?, limit?: number (default 500) }` | `{ paths, entries: [{ path, is_dir }], truncated }` (mtime desc; `entries` repeats `paths` in order and says which match is a folder) | `not_found`, `invalid_request` |
| `POST` | `/fs/grep` | `{ pattern, cwd?, glob?, limit?: number (default 200), max_bytes?: number (default 65536) }` | `{ matches: [{ path, line, text }], truncated }` | `not_found`, `invalid_request` |

The explorer endpoints below serve file managers (Thaali, Khisso). Unlike the calls above, every path here, read or write, must resolve inside the dadi home (`..` and symlinks are resolved first); anything else is `forbidden`. Writes also fail on the protected prefixes. An entry is `{ name, path, kind: "file" \| "folder" \| "symlink", size, modified (RFC3339), media_type }`; a symlink is reported as itself and never followed, and `media_type` is by extension (empty for folders, symlinks and unknown extensions).

| Method | Path | Request | Success | Errors |
| --- | --- | --- | --- | --- |
| `GET` | `/fs/list` | `?path=&hidden=1` (dotfiles only with `hidden=1`) | `{ path, entries }`, folders first then name (case-insensitive) | `not_found`, `forbidden`, `invalid_request` (also not a folder) |
| `GET` | `/fs/stat` | `?path=` | one entry; this is the tombstone check | `not_found`, `forbidden`, `invalid_request` |
| `GET` | `/fs/raw` | `?path=` | the file streamed inline: `Content-Type` (extension, else sniffed), `Content-Length`, `Content-Disposition: inline; filename*=UTF-8''…`, `ETag` (the `/fs/stat` etag in quotes; `If-None-Match` answers `304`), `Range`; no size cap | `not_found`, `forbidden`, `invalid_request` (a folder) |
| `POST` | `/fs/upload` | multipart: field `path` (target folder, sent first), then one `file` part; streamed, parents created, never overwrites (`name (2).ext`, `name (3).ext`); limit 200 MiB (`uploadMaxBytes`) | `{ path, name, size }` (the final path) | `payload_too_large` (413), `invalid_request`, `forbidden` |
| `POST` | `/fs/mkdir` | `{ path }` (parents created; an existing folder is fine) | `{ path }` | `forbidden`, `invalid_request`, `conflict` (a file is in the way) |
| `POST` | `/fs/move` | `{ from, to }` (rename or move; the parent of `to` must exist) | `{ path }` (the new path) | `conflict` (409, `to` exists; never overwrites), `invalid_request` (a folder into itself), `not_found`, `forbidden` (also the home itself) |
| `POST` | `/fs/trash` | `{ path }` | `{ path }` in `~/.trash/<yyyy-mm-dd>/<name>` (`name (2).ext` on a clash); the API never hard-deletes | `not_found`, `forbidden`, `invalid_request` (already in the trash) |

**Atomic writes, etags and attribution (2026-12-24).** `/fs/write` and `/fs/edit` replace a file through a temporary file in the same folder (written, synced, renamed over the target), so a failure or crash leaves the old content and no stray temp file; the mode and, where permitted, the owner of the file it replaces carry over (a new file is 0644). A file's **etag** is `<mtime ns>-<size>`, opaque to clients, returned by `/fs/stat` and `/fs/list` entries (files only), `/fs/read`, `/fs/write` and `/fs/edit`. Sending it back as `if_match` makes the write conditional: when the file changed, was replaced or is gone, nothing is written and the answer is `409 file_conflict` (the message names the current etag); without `if_match` the write is unconditional as before. The check and the rename are one step under a lock inside Nas, so two conditional writes cannot both win. Every mutation (`write`, `edit`, `upload`, `mkdir`, `move`, `trash`) accepts the optional header `X-Dadi-By: user` or `X-Dadi-By: helper:<task_id>` (anything else is `400 invalid_request`); absent is recorded as `unknown`. The terminal helper kit sends `helper:<task id>` on its writes and edits.

**`fs_changed` events.** Each mutation also publishes `{ "type": "fs_changed", "path", "mtime", "by", "at" }` on `GET /events` for each path it changed that lies in the dadi home: `mtime` is the path's modification time in nanoseconds, `0` when it is gone (so a move sends one event for the source, mtime 0, and one for the destination, and a trash likewise), `by` is the attribution above, `at` the publish time. Events share the helper-report buffer: they are not replayed, a slow subscriber loses them (logged `web_event_dropped`), and a client must refetch the files it has open (compare etags) when it reconnects. Nas does not watch the disk: a file changed by a command in a terminal is announced only by a later API write. The global `changed` signal is unchanged and still carries no folder, so a client refetches the open folder after its own writes.

### Home layout

`ensure-home.sh` creates these on first boot and only adds what is missing in an existing home. Visible: `Inbox/` (everything new: app uploads in `Inbox/<yyyy-mm>/`, browser downloads in `Inbox/Downloads/`), `School/` (`Semester N/COURSE CODE/`), `Projects/` (one folder per idea, named as the project spells itself; a git repo is a leaf and each project's manager decides its inner layout), `Documents/`, `Photos/`, `Videos/`. Toolchains and virtual environments live in `~/.local/share/dadi-toolchains/` and inside their projects; there are no scratch or backups folders. The terminal helper's charter states the working rules, not this folder list.

### Tasks (browser and terminal helpers)

A helper is a purpose-built operator for one browser tab or one shell, connected to a model but not an agent: no agent row, grants, memory or messaging. Every helper of a kind has the same charter (`service/helpers/<kind>/charter.md`; the terminal helper's is followed by `doctrine/`, its own copy of Ankur's engineering doctrine) and the same tools, and runs a loop on Dwar `/chat/complete` until it calls `finish`. `finish` takes `{answer, not_read?: [{source, symptom}], detail?, files?}` (a browser helper adds `state`: `done`, `needs` or `failed`) and is never refused; `detail`, of any length, is written to `<home>/.cache/dadi-helpers/<task id>/detail-<n>.txt` and its absolute path is the report's `detail`. Tasks of the two kinds have different lives, below.

**Terminal tasks** (`task/terminal/<id>`) are persistent: a task is addressed `task/<kind>/<id>`, its lifecycle is Nas's, never an agent's, and it keeps its history across steers. A steer that arrives mid-loop joins the history before the next step. There is no turn budget. Nas tracks progress per steer: a turn makes progress when any call returns a non-empty result it has not returned before in the steer; after 3 turns in a row without progress the next tool result carries `[no progress] 3 turns brought nothing new; ...`, once per stall, a fact and never an instruction to finish or ask. A terminal helper may `ask` (something only the agent or Ankur can give); `finish` ends a steer and the helper is idle with its history and resource intact. When a new steer follows a `finish`, each earlier finished steer reaches the model as its steer message and its report only, and the newest report message is marked `cache_breakpoint`. Tool results past 120,000 characters are cleared oldest first to short receipts (the newest 50,000 stay), and only a task's newest 3 screenshots stay whole. A turn that calls no tool is answered with a `[continue]` line and never fails the task. The whole request is kept under Anthropic's 100,000-token price step: the prompt is estimated at 3 characters per token and 1,800 tokens a screenshot, and when it would pass 97,000 tokens the oldest turns leave in one jump down to 87,000, whole; the history then opens with a `[trimmed]` note. A terminal task's shell closes one hour after the last action on it while no step runs (idle or asking), the same hour as an agent tab (`web.AgentTabLifetime`): an action is a steer, a step of its helper, or a report (`last_activity`); the task is then asleep and a steer wakes it transparently in a new shell in its directory; a task idle for 24 hours is forgotten. Tasks are saved under `$DADI_STATE_DIR/helpers/` and come back asleep after a Nas restart (a saved history whose tool calls and results no longer pair is cut back to its last sound message, logged `history_repaired`; one that breaks mid-run fails the task as `history_invalid`). Each report (`done`, `needs_input`, `failed`, `interrupted`, `stopped`) is published on `GET /events` as a `helper_report` event (`seq`, `task`, `agent_id` of the agent whose steer it answers, `state`, `text`, `files`, `detail`, `hosts`, `[]` for a terminal task, and `tab` while the task has one) and kept as the task's `last_report`.

**Browser runs** (`task/browser/<id>`) are atomic: one run is one steer on one tab, kept in memory, with a one-line record in `$DADI_STATE_DIR/helpers/runs/<id>.json` while it works. A restart removes agent tabs; at start Nas reports each run it finds a record for as `did_not_finish` (`did not finish: Nas restarted ...`, logged `helper_run_restarted`), keeps it listed in `GET /tasks` for 24 hours so a Hath that reconnects late reads it, and deletes the record. Its status is `working` or `finished`; its report state is `done`, `needs`, `failed`, `did_not_finish` (the step ceiling of 60 model turns passed; the text is `did not finish: <last state>`) or `interrupted` (`interrupted by Ankur`, or that the agent was retired). A helper never waits for the agent: failure and `needs` are ordinary results. The report's `text` is about 600 characters and answers exactly what was asked (a longer answer is cut and its full text goes to the `detail` file; `Not read:` lines are always kept whole). Each report also carries `tab`. A tab remembers, while it lives, only its last result, a short action log and the page outline of the end of the last run; every run starts from a new message made of the steer, that memory and the current page, and inside a run only the newest page outline stays whole and older tool results are cleared to receipts in one jump. Starting, ending and Ankur's actions on a tab (input, navigation, prompt answers, opening a view) count as use of it for its hour of life; Ankur's input never reaches a helper.

Every task also has a durable activity log, an append-only JSONL file `$DADI_STATE_DIR/helpers/log/<kind>-<id>.jsonl` (a subdirectory, so the task loader never sees it). It survives the task's forget and is pruned 30 days after its last write (`logRetention`, checked hourly by the sweeper). One JSON object per line, `seq` counting from 1 per task, `at` RFC3339Nano UTC, `agent` the agent steering the task at that moment: `steer` (`from`, `message` clipped to 4000 characters, `start` for the task's first steer), `turn` (`ms`, `stop_reason`, `usage`, `thinking` up to 4000 characters, `text` up to 2000, `calls`), `result` (`tool_use_id`, `name`, `is_error`, `chars`, `head` up to 2000, `ms`), `state` (`status`, `reason`) and `report` (`state`, `text` up to 4000, `files`, `detail`). Clipped text ends in `…`. A failed log write is logged as `helper log failed` and the helper carries on.

The terminal helper's tools: `run` (a command, its full output kept in `~/.cache/dadi-helpers/<task>/`; `background` returns a handle), `job` (follow or stop one), `read`, `search`, `edit`, `write`, `secret` (a command with Chaavi values in its environment, scrubbed from the output: a Secure Note by `name`, or any field of any item by `item` and `field`, such as a login's `password` or `totp` code, a card's `number`; several at once in `secrets`), `vault_find` (the folders, and items with their folder, non-secret values and the names of their secret fields), `vault_save` (create or update any item type, filed in a folder: secret fields are read from a `file` or a `command`'s output and never shown, a duplicate login or name is refused, `generate` makes a login's password) and `vault_trash`. It reaches its shell and files through Nas's own `/terminals` and `/fs` API.

| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| `POST` | `/tasks/terminal` | `{ agent_id, message, cwd? }` | `201` the task's view | `invalid_request`, `not_found` (unknown kind), `busy` (409) |
| `POST` | `/tasks/browser` | `{ agent_id, message, tab? }`: without `tab` a new tab opens in the agent's workspace (made on first use) | `200` `{ tab, task }` at once; the result arrives as a `helper_report` | `invalid_request`, `tab_gone` (404, the tab expired, was evicted or closed), `not_your_tab` (403, an open tab that is not one of the agent's own: another agent's, Ankur's, or a popup), `tab_working` (409), `busy` (409, `browser is full`: every agent tab is working), `web_unavailable` (503) |
| `GET` | `/tasks/browser/tabs?agent_id=` | — | `{ tabs: [{ tab, domain, title, url, minutes_since_use, working }] }`, the agent's open tabs | `invalid_request` |
| `POST` | `/tasks/browser/{id}/interrupt` | — | the run's view; the run ends after the current action completes with report state `interrupted`, text `interrupted by Ankur` | `not_found`, `conflict` (409, not working) |
| `POST` | `/tasks/terminal/{id}/steer` | `{ agent_id, message }` | the task's view | `invalid_request`, `not_found` (no such task, or forgotten), `busy` |
| `POST` | `/tasks/terminal/{id}/interrupt` | — | the task's view; the running command is cancelled and the loop ends at its next boundary with report state `interrupted`, text `interrupted by Ankur: ...`; the shell stays open and the task is `idle`. A second interrupt while it ends changes nothing | `not_found`, `conflict` (409, the task is not working: the browser's answer) |
| `POST` | `/tasks/terminal/{id}/halt` | — | the task's view, `stopped` | `not_found` |
| `GET` | `/tasks` | — | every task's view, most recently active first | — |
| `GET` | `/tasks/{kind}/{id}` | — | `{ task, kind, id, owner, steered_by, purpose, status: working \| idle \| asking \| asleep \| stopped for terminal tasks and working \| finished for browser runs, resource, state, tab (browser runs; a terminal task while it is awake and has a browser tree), created_at, last_activity, last_report }` | `not_found` |
| `GET` | `/tasks/{kind}/{id}/log?after_seq=0&limit=200` | — | `{ task, entries, next_seq }`: entries oldest first (limit default 200, max 1000); `next_seq` is the last seq returned, `null` when no later entry exists. Works for a forgotten task whose log remains | `invalid_request` (422), `not_found` (no log) |
| `GET` | `/tasks/usage?since=<RFC3339>` | — | `{ tasks: [{ task, kind, owner, steps, calls, input_tokens, output_tokens, cache_read_input_tokens, cache_creation_input_tokens, first_at, last_at }] }`, newest `last_at` first; `calls` counts turn rows, `steps` result rows, `owner` is the agent on the newest row, only rows at or after `since` count | `invalid_request` (422, `since` missing or invalid) |

#### Halt

`POST /tasks/terminal/{id}/halt` is the hard stop, open to any caller. Whatever the task is doing, it ends in status `stopped`: its loop takes no further step, its shell and every process under it are killed (through `DELETE /terminals/{id}?tree=true`), held steers are dropped, and a `stopped` report goes to the agent whose steer was in flight. A later steer revives the task like an asleep one, with its history; `stopped` survives a Nas restart. Halting a stopped task changes nothing; processes that start their own session (`setsid`) are not reached. Browser runs have no halt: `interrupt` ends one, and retiring an agent interrupts its runs before its workspace is removed.

#### Interrupting a terminal helper (2026-12-24)

Terminal helpers work like browser runs: the helper drives, there is no pause, hand back or takeover, and Ankur may interrupt. `POST /tasks/terminal/{id}/interrupt` cancels the command the helper has running in its shell and ends its loop: a model answer that arrives afterwards is dropped, the calls after the one running are answered `[not run] Ankur interrupted before this ran`, the steering agent gets a `helper_report` of state `interrupted` (text `interrupted by Ankur: its running command was cancelled and its shell stays open for the next steer`), the task goes `idle` and the shell stays alive for the next steer (steers that arrived meanwhile start the next stretch). Like the browser's, it answers `conflict` (409) for a task that is not working, and a repeat while the run is ending is a no-op. The foreground command is stopped by Nas's `POST /terminals/{id}/interrupt`: an exec in flight is ended through the exec's own kill path (the foreground process group is killed and the shell prints its exec marker, which Ctrl-C would make it skip), any other foreground command gets Ctrl-C and, if the pane is still busy after `TERMINAL_KILL_GRACE_SECONDS`, its foreground process group is killed (logged `interrupt_escalated`); with nothing running it answers `{interrupted: false}`; a stopped command is logged `command_interrupted`. An exec that was interrupted answers `interrupted: true, killed: true`.

**Typing into a helper's terminal** (`/web/tabs/{id}/pty`, `/terminals/{id}/keys`) is the browser's rule: Ankur's input on a driven browser tab never reaches the helper and pauses nothing, so input on a helper's shell passes through the pane untouched and changes no task state, and nothing is handed back. As with the browser, Thaali blocks input while `driving` is present and offers the interrupt; Nas takes no lock. **Rolling back:** the previous image paused a task on first input and answered `pause`, `resume` and `stop`; a `paused` task never survives a restart (it reloads asleep), and the new image has no such state, so nothing is needed.

#### The browser helper

Its tools (`service/helpers/browser/`, charter in `charter.md`): `look` (URL, title and a compact outline, cut at 6,000 characters, of the interactive elements and landmarks of every visible frame and open shadow root, each with a ref that stays with its element between looks; `scope` limits it to a ref or a text region; passwords read `filled`), `act` (a batch of click, type, select, key, scroll, check, upload, wait and dialog actions; each waits for its element to be visible, stable, enabled and uncovered and scrolls it into view; the action returns only after the page has settled (no navigation or script, stylesheet, XHR or fetch request in flight and no DOM change for 400 ms, at most 8 seconds) and the result says what changed (URL, title, dialog, download) and either `settled after <n> ms` or `did not settle within <n> ms: <reason>`, a failed or timed-out settle being reported and never retried; `wait` is an explicit action capped at 30 seconds; the batch stops at the first failure and nothing is ever re-run), `extract` (a table, list or the page's text as CSV, JSON or text, following next-page and load-more for `pages` pages; a text extract reads every frame, main frame first, and the text inside each open shadow root, and a result over 8,000 characters is cut with a note to narrow `what`; it is never written to a file, which the helper cannot read), `screenshot` (a PNG saved under `~/.cache/dadi-helpers/<task>/` and returned in the result as an image the helper's own model sees; `scope` limits it to a ref; once the session has put a vault value in a page, the capture hides it wherever the page shows it: the fields the helper filled, any other field or select holding it, and every occurrence in the page's text (a greeting, a confirmation line) become dots or blank for the picture and are put back after, matched without regard to case, with the digit-group spellings of a long number, in every frame and open shadow root, and the result says vault values are drawn as dots; no picture is taken, and the result says to read the page with `look`, only when a value cannot be masked (it is split across elements, a frame cannot be read, or the page has a canvas beside a filled field), and that is a result, not a failed call. Not covered: text drawn into a canvas or an image on a page without a filled field, closed shadow roots, and a value under 4 characters (a CVV, a month) anywhere but the field the kit filled, since such a value is not recognised in text; a PNG over 8 MiB is saved but not shown, and the result says to take it again with a smaller scope), `navigate` (the outline comes once the page has rendered one, for up to 8 seconds after the load, as does the page read after an `act`; a URL that turns into a download comes back as the download), `vault_fill` with no `item` (signs in with the Chaavi login for the page the tab is on, found by its registrable domain and narrowed to the item whose address is the page's host or its nearest parent domain (all of the domain's items when none names the host): passkey first, loaded into the tab's virtual authenticator with a reload, then, each only when the page shows it, the login page's single sign-on link (MSU NetID, SSO, SAML), the Next of a sign-in page whose address is already filled (waiting up to 8 seconds for that page to render after the link), Okta's Security Key or Biometric Authenticator row and its Next button, so the result is the signed-in page or the page that blocks it; else the username and password filled straight from Chaavi into the page, remember this device ticked; `needs_code` when a one-time code is asked for; `item` picks a login, of this site or another (a word from its name, username or custom fields picks among several of one host; its custom fields fill the inputs that name them, on any step), and the one login with a passkey is used without it, except with `use: login`, which then asks for `item`; `use` forces `passkey`, `login` or `totp`), `vault_find` (the folders and the items with their folder), `vault_fill` with an `item` (a card, identity, passport, license, bank account or login filled into the page's form by autocomplete tokens and labels, selects included; controls left alone are named; `scope`, `only` and `skip` narrow it, `fields` types given fields into given refs), `vault_save` (create or update any item type and custom fields in a named folder, refusing a duplicate and an unfiled item; a secret field is read from a page `ref`, never given as text; `generate` makes a login's password) and `vault_trash`, `download`, `note_site` and `upload`. A value a `vault_*` tool puts in a page is never in a result or an outline: the control reads `filled`, and the session scrubs the value and its digit-group spellings from every result. Sign-in also fills the authenticator code of a login that has a key (`use: totp` when the page asks later); a code the site texts finishes `needs`; one emailed to the owner the helper reads in Gmail by navigating its own tab there. Every call acts on the run's tab; a popup the page opens is adopted into the run, becomes the page the tools act on, and dies with the tab. `look` with `page` (`"tab"`, or a popup's id from a result) moves between the tab and its popups, and any other id is refused; when popups are open a look starts with a `page:` line naming the page and the others. No tool opens, lists, switches to or closes another tab, a window or the browser, and a run never closes its tab: the tab ends by its expiry or by Ankur. A request still in flight after 3 seconds counts as a long poll and no longer holds a settle. A call ends after 90 seconds (the `download` tool after 10 minutes), and a command that runs in the page ends after 30 seconds or as soon as the page opens a JavaScript dialog, which holds the page until a `dialog` action answers it; `navigate`, `look`, `extract`, `screenshot` and `vault_fill` wait for the main frame's load and try once more when the page replaced its execution context under them (so does the page read after an `act`, which is never repeated itself) (`act`, `upload` and `download` never repeat). From the third failed call in a row on one site its error ends with a `[failures] <n> calls in a row failed on <host>: <latest errors>` fact, which holds no instruction. Downloads land in `$DADI_HOME/Inbox/Downloads` under their own names.

The helper drives its tab through the hub's sessions (`Hub.Send` and `Hub.ListenSessions`): one CDP session per tab, owned by the hub and shared with streaming and input, because Chromium turns a tab's WebAuthn authenticator off when any other session on the tab detaches. Frames in other processes are reached through the child sessions the hub follows. A run sees and acts on its own tab and the popups it opened, nothing else. Every agent tab uses the browser default viewport.

**Site profiles.** What is known about a host lives in `$DADI_STATE_DIR/sites/<host>.json`, one file per host, written only through `note_site({host, field, value})` and never in git: `sign_in` (`{method: passkey|login|decs, item}`; a passkey or login needs the Chaavi item's title, DECS has none), `time_zone_shown` (a string) and `blocks` (a symptom string, stored with the day it was noted). Any other field, a value of the wrong shape or a host that is not a bare host name is rejected. The first `navigate` to a host in a tab ends with that host's profile (`[site profile <host>] ...`); the host is not shown again for that tab. Profiles are the same for every helper and every agent; to seed one, put its JSON file in that directory.

**Workspaces.** A steer without a `tab` opens a blank tab in the agent's own workspace, an agent workspace owned by the agent, created on first use (see Agent workspaces); a reactivated agent gets one the same way. The profile (sign-ins, remembered devices) is the workspace's, shared by every tab of that agent. The tab's own id in the web tree is the handle the agent steers with. Tabs the helper opens are recorded as created by `agent:<id>`. Opening a tab when the browser is full evicts the least recently used agent tab no helper is working; when every agent tab is working the steer fails `busy` (`browser is full`). There is no per-agent tab limit.

**Agent workspaces.** `live` (on agent workspaces only) is true when the workspace has a tab; the tree recomputes it on every commit (announced by the ordinary `web_changed`). A client lists only live agent workspaces; the others stay on disk with their sign-ins. Lifecycle is Hath's: Hath is the source of truth for agents, and Nas never calls Hath. `DELETE /web/agent-workspaces/{agent_id}` interrupts the agent's running browser runs, then deletes the workspace, its tabs and its profile folder through the ordinary delete path (stop Chromium, commit, remove the folder), logged `web_agent_workspace_removed`; an agent with no workspace answers `removed: false`. Hath calls it when it retires an agent (`manage_agent` with `retired: true`; stopping a task or an agent is not a retirement), and that event is the only thing that removes an agent workspace: Hath's start-up pass over `GET /web/agent-workspaces` only logs counts. Workspaces of agents retired earlier stay on disk, not live and so hidden. Retiring is reversible in Hath, so reactivating an agent gets a fresh workspace and its sites must be signed in to again.

**Owner migration (BRIDGE).** A tree file of schema 1 (workspace groups) is converted once at start: it is first copied, once and never overwritten, to `web/tree.schema1.json` (the file the previous Nas image reads after a rollback; restore it as `tree.json` together with `agents.json`, which is kept), then the groups are dropped, their workspaces follow the top-level ones in the order the tree showed them, the file is rewritten as schema 2 and `web_tree_migrated` logs the counts. Before the manager, helpers or the kit start, the workspaces `web/agents.json` recorded for agents take their owner and their tabs lose pins so they can expire (`web_agent_owners_adopted` logs adopted, already-owned and missing counts; each entry that cannot apply, and each former group workspace no agent claimed, is logged `web_agent_owner_unmatched`). Adoption is idempotent and resumable and never deletes `agents.json`; if it fails, the browser stays unavailable (503 `web_unavailable`, Nas keeps serving the rest) until a start succeeds, so no agent gets a second workspace meanwhile. No profile folder is touched. Removal step: once every appliance has started this Nas and no rollback is wanted, delete `flattenLegacy`, `legacyTree` and `backupLegacyTree` in `service/web/persist.go`, `Store.AdoptAgentOwners`, `AdoptLegacyOwners`, the call in `service/webstart.go`, their tests, `legacySchemaVersion`, `web/agents.json`, `web/tree.schema1.json` and this paragraph. `DELETE /web/agent-workspaces/{agent_id}` shares the user API's open mux (Nas has no caller identity on `/web`); only Hath is meant to call it, and that is accepted.

**Helper file links (BRIDGE).** The link scheme for files is `file:///abs/path`; `box://` is retired. When Nas loads a helper task file (`$DADI_STATE_DIR/helpers/<kind>-<id>.json`) it rewrites every Markdown link target `](box://` to `](file://` and writes the file back atomically (idempotent; prose and the append-only `helpers/log/*` journals are untouched). Removal step: once every box has loaded its helper tasks on this Nas, delete `rewriteRetiredBoxLinks` and its call in `NewRunner` (`service/helpers/runner.go`).

**Favorites retired (BRIDGE).** Favorite tabs are gone: `Tab.favorite`, `Tree.favorites`, the `favorite` and `favorite_after` PATCH fields, `DeleteResult.favorites_removed` and `web_deleted.favorites_removed` no longer exist, and a PATCH or create body naming one is refused (`invalid_request`, strict decode). The tree stays schema 3 on purpose. A tree file written before still holds the keys, and Nas decodes the tree strictly, so `readTree` first strips exactly those two keys (`dropFavorites`), once, at start: it copies the file, once and never overwriting, to `web/tree.pre-no-favorites.json`, rewrites `tree.json` without them and logs `web_tree_migrated` with `favorites_dropped`. A favorite was already a pinned tab, so it stays pinned where it was; nothing else changes, and a tree without the keys is untouched (the step is idempotent). **Rolling back the Nas image:** the previous image reads the new `tree.json` as it is (no `favorites` list and no flagged tab agree, and a schema-3 file with the keys absent decodes), so no action is needed and no favorite comes back; to get the favorites back, stop Nas and restore `tree.pre-no-favorites.json` over `tree.json` (changes since are lost). **Clients:** a client that requires `favorites` in the tree or `favorites_removed` in the delete answer fails to decode this Nas, so ship clients that no longer read them before this image. Removal step: once every appliance has started this Nas and no rollback is wanted, delete `dropFavorites`, `favoritesBackupName`, the third result of `readTree` and its handling in `Open` (`service/web/persist.go`, `store.go`), `TestATreeWithFavoritesLoadsKeepsItsBackupAndDropsThem`, `TestDroppingFavoritesIsIdempotentAndNeverReplacesTheBackup` and `TestDropFavoritesLeavesAnUnreadableFileForTheStrictDecode`, `web/tree.pre-no-favorites.json` and this paragraph.

**Pinned bookmark.** A pinned tab is a bookmark: `pinned_url` is its address and `url` the page it is on now; the wire rules are in `service/web/testdata/contract.md` ("Pinned bookmark"). The tree stays schema 3 and the file is not rewritten for it: a pinned tab with no `pinned_url` takes its `url` when the tree loads, and the next ordinary write stores it. **Rolling back the Nas image after a pinned tab has been written:** the previous image decodes the tree strictly and refuses `pinned_url` (`/web/*` answers 503 `web_unavailable`); stop Nas and strip it, `jq '.tabs |= map(del(.pinned_url))' tree.json > tree.new && mv tree.new tree.json`. There is no Nas route that records a local tab being closed, so the reset of `url` to `pinned_url` on close is the device's report.

**Rollout order.** Deploy Nas before Hath, with the box idle, and Hath straight after. The new Nas answers browser tasks with status `finished` and report states `needs`, `did_not_finish` and `interrupted`, which an old Hath's strict schemas reject, so every `GET /tasks` of an old Hath (its report reconcile, `stopAgent`, pending items) fails once a browser run exists; and an old Hath's `steer_browser` with an id calls `POST /tasks/browser/{id}/steer`, which no longer exists. The window is from the Nas deploy to the Hath deploy. A new Hath on the old Nas fails `POST /tasks/browser` bodies it does not know and gets the old browser states it no longer lists, so do not run it that way.

**Agent tab schema and old browser tasks (BRIDGE).** A tree file of schema 2 is upgraded once at start: it is first copied, once and never overwritten, to `web/tree.schema2.json` (what the previous Nas image reads after a rollback), then the agent-tab fields the new contract has no use for (`attached`, `user_touched_at`) are dropped, `last_active_at` becomes `last_used_at`, and the file is rewritten as schema 3. Browser helper tasks the earlier Nas saved (`helpers/browser-*.json`) are deleted at the first start of this one and logged `helper_tasks_dropped` with the counts of tasks and history messages (a file that cannot be parsed is logged `helper_task_corrupt` and deleted too); their activity logs stay until pruned. Removal step: once every appliance has started this Nas, delete `upgradeAgentTabs` and `agentTabSchemaVersion` in `service/web/persist.go`, `dropStoredBrowserTasks` in `service/helpers/tabruns.go` and its call in `NewRunner`, their tests, `web/tree.schema2.json` and this paragraph.

**Legacy browser folders (BRIDGE).** Before the browser tree, each agent's Chromium profiles were `$DADI_STATE_DIR/browsers/<agent>/<n>`. At start, before any helper wakes, Nas gives each agent that has such folders an agent workspace whose profile is the folder `sites.json` records as most recently holding a sign-in, else folder `1` (else the lowest numbered folder), moved into `web/profiles/<workspace id>`. Each agent is handled alone: an error is logged `web_legacy_profile_failed` (`will_retry_next_start` says whether the next start tries again) and the others go on. `web/legacy-profiles.json` records a move under way and `web/legacy-profiles-done.json` the agents finished, written only once the profile is in place, so a crash at any point is finished at the next start and a re-run changes nothing. A workspace a helper already made is migrated into when its profile folder is empty; a profile that holds data is never overwritten (that agent is logged `web_legacy_profile_skipped` or blocked, the others unaffected) and nothing is deleted. Other folders are left on disk, untouched and never launched. On upgrade the appliance reboots, which clears the old Chromium and Xvfb pool; Nas removes nothing. Removal step: once every appliance has started a Nas with this code (`journalctl -u nas | grep web_legacy_profile` shows the moves, or none left), delete `service/helpers/browser/legacy.go` and its test, the call and the `browsersDir` field in `service/`, the compose `browsers_data` volume, and this paragraph; the leftover folders may then be deleted by hand.

**Memory.** The browser tree's governor admits each tab against `BROWSER_CGROUP` (see Web processes); a steer whose new tab cannot be admitted gets `busy` (`browser is full`) only when every agent tab is working.

Chromium binary defaults to `chromium-browser` (Fedora). Set `CHROMIUM_BIN` (Compose/dev image sets `chromium`).

Caddy `http://nas.dadi` is a plain `reverse_proxy` to Nas (`127.0.0.1:8092` in prod, `nas-service:8080` in Compose). Caddy proxies WebSocket upgrades by default — no extra config required for CDP.

Log query example:

```sh
curl -s 'http://nas.dadi/logs/services'
curl -sG 'http://nas.dadi/logs' \
  --data-urlencode 'services=dwar,yaad' \
  --data-urlencode 'level=error' \
  --data-urlencode 'q=timeout'
```

`GET /logs/services` is Loki `service` labels unioned with the modules Nas health-checks.

### Updates

`POST /pull_updates` with required body `{ "scope": "modules" | "os" | "all" }`:

| Runtime | `modules` | `os` / `all` |
| --- | --- | --- |
| podman | `podman auto-update` (floating module images) | `dadi-os stage`, then reboot when a deployment is staged (see OS updates) |
| compose | `compose pull` + `up -d` | `400 invalid_request` |

Module images float on `:latest` with `AutoUpdate=registry`, so `podman auto-update` pulls what CI published and restarts the units whose image changed (a unit that fails to start on the new image is rolled back to the previous one by podman). `modules` is the on-demand deploy: the owner can call it any time, and `podman-auto-update.timer` runs the same command at 02:00 daily by default. The run happens in the background: `202` returns the run immediately (`{ "state": "running", "scope", "started_at", "reboot_required": false }`), so callers aren't cut off when `podman auto-update` restarts Hath. A second request while one is running gets `409 busy`. When the run stages a new bootc deployment, Nas runs `systemctl reboot` itself.

#### How a module deploys

A module's CI (test, then publish after it passes) pushes `ghcr.io/dadi-os/<module>:latest`. Nothing is committed in this repo. The box picks it up at the next 02:00 `podman-auto-update` or at once on `POST /pull_updates {"scope":"modules"}`. Podman restarts each changed unit (the migrate unit and the module share an image; the migrate unit runs `node dist/db/migrate.js`, then the module starts). It checks that the unit starts, and rolls the unit back to the previous image when it does not. Two rules keep this safe:

- **Migrations are additive and backward compatible (expand, then contract).** A release may add tables, columns and indexes and make code tolerate both shapes; it drops or renames a column or table only in a later release, once no running or rollback-target image reads it. The previous image must still run on data the new one migrated, because both an auto-update rollback and an OS rollback leave `/var` as the newer image left it. A destructive migration is a two-step release.
- **Units restart independently.** `podman auto-update` restarts the changed units one after another in no promised order. Quadlet ordering only governs starts: `hath` is `After=dwar.service`, and each module is `After=` its migrate unit with `PartOf=` it, so restarting a migrate unit restarts its module after the migration ends. If a module restarts while a dependency is still down (Hath before Dwar returns), the module retries that dependency; it neither crashes the update nor waits for it, and other modules recover on their next call. Restarts cut running agent turns and reminder wakes; the 02:00 timer is chosen for quiet hours, and an on-demand `modules` call is the owner's choice of moment.

#### One-time step on the existing box

This is not done by the OS image and was not done by the change that introduced it. The existing box runs an OS image with per-module sha pins baked in, and Hath is additionally pinned by hand drop-ins in `/etc` that override the quadlet. After the OS image with floating modules is deployed, the owner must run on the box:

```
sudo rm -f /etc/containers/systemd/hath.container.d/10-pin.conf /etc/containers/systemd/hath-migrate.container.d/10-pin.conf
ls -d /etc/containers/systemd/*.container.d 2>/dev/null   # delete any other module drop-in that sets Image= the same way
sudo rmdir /etc/containers/systemd/hath.container.d /etc/containers/systemd/hath-migrate.container.d 2>/dev/null
sudo systemctl daemon-reload
sudo systemctl enable --now podman-auto-update.timer   # normally enabled by the image already
sudo podman auto-update --dry-run                       # lists each module as pending or false
```

Without this Hath stays on its pinned sha. Then `POST /pull_updates {"scope":"modules"}` (or the next 02:00) moves everything to `:latest`.

`GET /pull_updates` returns the latest run: `state` is `idle`, `running`, `succeeded`, `rebooting`, or `failed`, plus `scope`, `started_at`, `finished_at`, `reboot_required`, and `error`. It lives in Nas memory and resets to `idle` when Nas restarts.

## Topology

### Production (host + app containers)

| Unit | Kind | Notes |
| --- | --- | --- |
| `headscale` | host systemd | control plane; `:8080` |
| `bootstrap` | host oneshot | Headscale user + host mesh auth key |
| `tailscaled` + `dadi-tailscale` | host | mesh node `os` → MagicDNS `os.dadi` |
| `caddy` | host systemd | `:80` mesh Host-header; `:443` public Headscale |
| `nas` | host systemd | control API on `127.0.0.1:8092` |
| `loki` / `alloy` | host systemd | logs |
| `dadi-core.slice` | host slice | holds `headscale`, `caddy`, `nas`, `tailscaled`, the five module services and their three Postgres services (each via a `Slice=dadi-core.slice` drop-in with `OOMScoreAdjust=-500`); `MemoryLow=20%`, `CPUWeight=200`, `IOWeight=200`, `ManagedOOMPreference=avoid`, so under memory pressure reclaim and both OOM killers take browsers and terminals first |
| `dadi-browsers.slice` | host slice | transient scopes for nas-spawned Chromium, capped as one pool with no browser-count limit; `MemoryHigh=50%`, `MemoryMax=60%`, `MemorySwapMax=25%`, `CPUQuota=400%`, `CPUWeight=50`, `IOWeight=50`, and systemd-oomd kills it first (`ManagedOOMSwap=kill`, `ManagedOOMMemoryPressure=kill`) |
| `dadi-terminals.slice` | host slice | the transient scope holding the tmux server (started by the first `new-session`) and every terminal's shell and build; `MemoryHigh=20%`, `MemoryMax=25%` |
| `zram0` | host swap | `zram-generator`, size = RAM, zstd; there is no disk swap |
| `getty@tty1` | host console | autologin `dadi`; the default target is `multi-user`, so no display server runs on the box |
| `dwar` / `yaad` / `hath` / `ghar` / `chaavi` (+ postgres / migrate) | podman quadlets | module images float on `:latest` with `AutoUpdate=registry`, Postgres images are pinned (see Pinned inputs); `127.0.0.1:8081–8085` (`ghar` uses `Network=host`, binds loopback; Chaavi, `/v1` and the Bitwarden vault together, on `8085`) |

Postgres quadlets set `RunInit=true` so the `pg_isready` health check is reaped by init. PostgreSQL 18 is otherwise PID 1 and crash-recovers when that child dies. `yaad`, `hath`, and `ghar`, and their migrate units, `BindsTo` their postgres unit and are `WantedBy` it, so a postgres restart stops them and starts them again. Those postgres units allow 300s to start and 180s to stop. Dev Compose sets `init: true` on the same three databases.

### Development (Mac Compose, headless)

| Service | Image source | Internal address |
| --- | --- | --- |
| `caddy` | `caddy:2-alpine` | host port 80; CORS for `Origin: http://thaali.dadi` |
| `thaali` | `../thaali` `dev` target (Vite) | `*:8080` → `http://thaali.dadi` |
| `dwar` / `yaad` / `hath` / `ghar` / `chaavi` | sibling builds (Chaavi builds the Vaultwarden fork from `../chaavi/docker/Dockerfile.alpine`, with `EXPERIMENTAL_CLIENT_FEATURE_FLAGS=pm-32009-new-item-types` so clients can create bank accounts, driver's licenses and passports) | `*:8080` (Matter does not work on Mac Docker); Chaavi at `http://chaavi.dadi` |
| `nas-service` | `./service` | host `8092` |
| `loki` / `alloy` | official images | log pipeline |
| `headscale` / `tailscale` | official images | mesh |

| Environment | Runtime | Definition |
| --- | --- | --- |
| Development | Docker Compose on a Mac (headless) | `docker-compose.yml` |
| Production | bootc host systemd + podman modules | units + quadlets under `/etc/containers/systemd/` |

Same `*.dadi` names in both environments. Dev has no console; the UI under test is browser Thaali. Chaavi is `http://chaavi.dadi` for `/v1*` + `/health` and `https://chaavi.dadi` for the Bitwarden web vault / extension (the same container serves both) (mesh CA under `$DADI_STATE_DIR/caddy/tls/`; Thaali installs it on join). The Nas restart name is `chaavi` (the old `chaavi-vault` module is gone).

### Public relay

The box sits behind NAT it does not control, so it cannot take inbound connections. An Oracle Cloud Always Free VM with a public IP forwards TCP 80 and 443 over a WireGuard link the box opens outward; TLS terminates on the box (Caddy, Let's Encrypt via the forwarded port 80), so Headscale's `/ts2021` upgrade passes untouched. Cloudflare Tunnel cannot carry that upgrade, which is why it was dropped.

1. Create the VM (Ubuntu 24.04, user `ubuntu`), reserve its public IP, and open TCP 80, TCP 443 and UDP 51820 in its VCN security list. Point a DNS A record for the hostname at the IP.
2. On the box: `sudo dadi-relay key` prints the box public key.
3. On the VM: `sudo ./vm-setup.sh <box public key>` (copy `relay/vm-setup.sh` over first) prints the VM public key.
4. On the box: `sudo dadi-relay up <hostname> <vm public ip> <vm public key>` writes the WireGuard config and hostname, brings the link up and publishes Headscale at `https://<hostname>`.
5. Add Headscale's `listen_addr: 127.0.0.1:8080` to `/var/lib/dadi/headscale/config.yaml` on existing boxes (the seed copy only applies to new ones), then re-provision every device.

### First install

CD builds an Anaconda ISO whenever `os/**` or `service/**` changes and publishes it on the `dadiOS-latest` GitHub Release (also `dadiOS-<sha>`). Install is automated except for an interactive disk selection on the console.

1. Set repo secret `DADIOS_LUKS_PASSPHRASE` (no quotes, `#`, or backslashes).
2. Download all `dadiOS-amd64.iso.*` parts from the `dadiOS-latest` release and reassemble: `cat dadiOS-amd64.iso.* > dadiOS-amd64.iso`.
3. Flash to USB; boot the target machine with a keyboard attached. The installer lists fixed disks (NVMe first), asks which one to use, and requires typing `YES` before wiping. **Only that disk is reformatted**; other disks are left alone.
4. Kickstart writes `/var/lib/dadi/luks-enroll.key` (no trailing newline) and best-effort TPM-enrolls during `%post`. The volume key is a kernel logon key after unlock, so `systemd-cryptenroll` cannot read it from the keyring — that file is the enroll credential. First boot of the installed OS reseals to PCR 7 (so the seal matches disk boot, not the installer USB) and shreds the key. If `%post` enroll succeeded against PCR 7, that boot unlocks from the TPM; otherwise type the ISO passphrase once. Later boots unlock without it unless Secure Boot policy changes (recovery is still slot 0).
5. The tty1 console autologins as `dadi` and shows the `dadi` command list. There is no lock screen; lid close and idle do not sleep (`dadi-inhibit-idle.service`).
6. Add an SSH user with `dadi users set NAME` on the console. SSH as that user with the password you set; the same login opens the `dadi` SMB share over the mesh. `dadi` is not allowed to SSH.
7. Set up the public relay (below). Headscale is published at `https://<hostname>` (`GET /headscale/publish`) and the setup code embeds that URL, so devices provision and cold-start from any network.
8. Add devices: on the box run `dadi devices add NAME`, which prints the setup code, and paste it into the dadi app on the new device (`--qr` also draws a QR to scan; the first device is the one that needs the pasted text). Node names must be unique. Re-provision after a LAN address change.

### `dadi` CLI

`/usr/bin/dadi` (`os/usr/bin/dadi`, bash over `curl` and `jq`) sets the box up from a terminal through the Nas API on `127.0.0.1:8092`; it replaced the Plasma Preferences app. Secrets come from a hidden prompt or stdin, never argv, and `dadi keys` shows only the last four characters of an API key and only whether the Chaavi password is set.

| Command | Does |
| --- | --- |
| `dadi users` | SSH users (`GET /access`) and TPM state |
| `dadi users set NAME` | add a user or change a password (`POST /access/users`) |
| `dadi users remove NAME` | `DELETE /access/users/{name}` |
| `dadi keys` | `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `OPENAI_API_KEY`, `DEEPGRAM_API_KEY` (Dwar) and `CHAAVI_EMAIL`, `CHAAVI_PASSWORD` (Chaavi), masked |
| `dadi keys set KEY` / `unset KEY` | `PUT /modules/{dwar,chaavi}/settings` with the module's whole env block; the module restarts |
| `dadi devices` | `GET /clients` |
| `dadi devices add NAME [--qr]` | `POST /provision`; prints the setup code to paste into the new device (Thaali and Khisso both accept a pasted code), and `--qr` also draws it with `qrencode` |

`os/test/dadi-cli.sh` runs it against a stub of those endpoints in CI.

Day-2: `sudo dadi-os upgrade` for nas/infra (stages and reboots; see OS updates); module images deploy themselves (`podman-auto-update.timer` at 02:00, or on demand with `POST /pull_updates` scope `modules` or `sudo podman auto-update`; see How a module deploys). Rollback: `sudo dadi-os rollback && sudo systemctl reboot`, never a bare `bootc rollback` or `rpm-ostree rollback`. If a firmware/Secure Boot change forces the LUKS passphrase again, write the ISO passphrase to `/var/lib/dadi/luks-enroll.key` with `printf '%s'` (no newline), `chmod 400`, and `systemctl start dadi-tpm-enroll` (the unit wipes the old TPM slot, reseals PCR 7, and shreds the key).

Dev Compose data is disposable: `docker compose down -v` and start fresh.

### OS updates

The box takes OS images only from `:latest`, which CI moves after `nas-smoke` passes. `podman-auto-update.timer` runs at 02:00 (module images, usually a minute or two) and `dadi-os-update.timer` at 02:30, with `dadi-os-update.service` ordered `After=podman-auto-update.service`: module restarts finish and settle before an OS reboot is staged, and a module update never lands during the reboot window. The boot check then judges the OS image on modules that already passed their own start check. `dadi-os-update.timer` runs `dadi-os upgrade`: it stages the new image with `bootc upgrade`, records it in `/var/lib/dadi/os-update/pending.json` and reboots. Fedora's `bootc-fetch-apply-updates.timer` is masked; it applied any `:latest` at a random hour. `POST /pull_updates` with `os` stages through `dadi-os stage` too.

After that boot, `dadi-os-health.service` checks for up to 15 minutes: `headscale`, `tailscaled`, `caddy` and `nas` active; Headscale `/health`; every module healthy in Nas `GET /status`; tailscaled `Running`; and a TSMP ping (WireGuard data path) to at least one mesh device that is online. When no device is online it logs `mesh_unverified` and passes. A failure logs `os_update_unhealthy` with the failed checks, adds the digest to `/var/lib/dadi/os-update/rejected` (never staged again), runs `dadi-os rollback` and reboots. Read the outcome with `journalctl -u dadi-os-health -u dadi-os-update`.

Each ostree deployment has its own `/etc`, and a rollback boots the old one's copy. `dadi-os rollback` first copies the locally changed operator state (`ostree admin config-diff`) into the rollback deployment: `passwd`/`shadow`/`group`/`gshadow`/`subuid`/`subgid` (SSH users), `ssh/`, `wireguard/` (relay) and `localtime`; and the whole `containers/systemd/` tree, so a rollback never moves a Postgres image back against data already migrated forward (and never re-pins a module an older OS image still pinned). Modules are not pinned to the OS: they float and an OS rollback leaves them on whatever image they run. `dadi-os stage` pulls only the images the staged quadlets still pin (Postgres, pgvector) and refuses to reboot into an OS whose pinned image cannot be pulled. `/var` is shared, so rollback does not undo data migrations: Postgres schemas and Headscale's database stay as the newer image left them, which is why module migrations must be additive (see How a module deploys).

Tailscale and Headscale are pinned as a pair in `os/Containerfile`. Tailscale 1.106 (capver 152) uses hybrid post-quantum WireGuard handshakes with any peer whose control-reported `Cap` is at least 152. Headscale before 0.29.8 reports each peer with the viewer's capver, so a 1.106 box cannot reach the 1.82 apps (incident 2026-12-03). Moving Tailscale past 1.104 needs Headscale 0.29.8 or later, and `nas-smoke` must pass.

### Pinned inputs

What the mesh and the database engines depend on is pinned and changes only by a commit here. The dadi module images are ours and float. Pinning them was the answer to the 2026-12-03 Tailscale break (an OS rollback must not move a module back against migrated data); three safety nets replace it: a module image reaches `:latest` only after its own CI passes (publish runs after ci), `podman auto-update` rolls a unit back to the previous image when the new one fails to start, and migrations are additive so a rolled-back image still runs on migrated data. The Fedora base, kernel and other rpms float so security fixes arrive, gated by `nas-smoke`, the boot check and rollback. CI requires every quadlet image to be `version@digest` with no `AutoUpdate=`, except `ghcr.io/dadi-os/{dwar,yaad,hath,ghar,chaavi}:latest` (and their migrate units), which must be `:latest` with `AutoUpdate=registry`.

| Input | Where | State | Why |
| --- | --- | --- | --- |
| Tailscale rpm | `os/Containerfile` `TAILSCALE_VERSION` | pinned 1.104.7 | mesh data path; paired with Headscale |
| Headscale | `os/Containerfile` `FROM headscale/headscale` | pinned 0.26.1 | control plane, its SQLite schema in `/var` |
| Caddy, Loki, Alloy | `os/Containerfile` `FROM` | pinned 2.9.1, 3.4.2, v1.7.1 | public Headscale path, logs |
| Module images (dwar, yaad, hath, ghar, chaavi, and migrate units) | quadlets `Image=` | floating `:latest`, `AutoUpdate=registry` | ours; gated by their CI, podman rollback and additive migrations |
| Postgres, pgvector | quadlets `Image=` | pinned version@digest (18.6; pgvector 0.8.6) | database files in `/var` |
| Dev Compose images | `docker-compose.yml` | third-party pinned to the same versions; modules built from source | parity with the box |
| Fedora bootc base, kernel, other rpms | `os/Containerfile` | floating | security fixes; gated as above |
| Go builder | `os/Containerfile` `golang:1.23-bookworm` | floating patch | builds Nas only; `go.mod` fixes the language version |
| DERP map | Headscale `derp.urls` | floating (fetched every 24h) | Tailscale's public relays; no self-hosted DERP |
| Relay VM packages | `relay/vm-setup.sh` | floating (Ubuntu apt) | one-time setup of a separate VM |

### Host firewall (nftables)

Ruleset: `/etc/nftables/dadi.nft` (loaded by `nftables.service`). Default-deny input except loopback, Tailscale (`tailscale0`), SSH, Headscale (TCP 8080), Caddy HTTP/HTTPS (TCP 80/443), Matter on the LAN (UDP 5353 / 5540 + IPv6 multicast), and container DNS (UDP/TCP 53 from `podman*` / `cni-podman*` to aardvark-dns). ICMPv6 is accepted so neighbor discovery works. SMB (TCP 445) is not opened, so the `dadi` share is reachable only over `tailscale0`. Ghar's HTTP port `8084` is explicitly dropped off-loopback; the process also binds `127.0.0.1` only. Caddy aborts `*.dadi` vhosts from non-mesh, non-loopback, non-podman (`10.88.0.0/16`, `10.89.0.0/16`) source IPs.

## Console (dadiOS)

The box runs no display server. The default target is `multi-user`; tty1 autologins as `dadi` (`os/etc/systemd/system/getty@tty1.service.d/dadi-autologin.conf`) and `os/etc/motd.d/dadi` lists the `dadi` commands. Lid, idle and sleep keys are ignored (`os/etc/systemd/logind.conf.d/dadi-lid.conf`, `dadi-inhibit-idle.service`). `dadi-tpm-enroll.service` seals LUKS to PCR 7 through `/var/lib/dadi/luks-enroll.key` (shredded after seal; 45s cap; no TTY wait). The Plymouth theme `dadi` is the boot splash. `dadi` may reboot and power off through polkit (`os/etc/polkit-1/rules.d/20-dadi.rules`).

## Mesh

Headscale is the control plane; Tailscale clients join the mesh. Dev Headscale is `localhost:8080`; production clients use `https://<relay hostname>` minted at provision. Host/sidecar hostname `os` should be the first node so MagicDNS extra records match `100.64.0.1`. Publish/provision also insert any missing `*.dadi` A records for modules Nas health-checks.

| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| `GET` | `/clients` | — | `{ clients: [{ node_name, online, pending, last_seen, ip_addresses, os?, relay?, tags? }] }` (`pending` is a setup name reserved ~1h until the device joins). The box's own node is not listed: it is the `Self` of the host tailscaled LocalAPI, matched by hostname or tailscale IP; with no LocalAPI socket (compose dev) nothing is hidden. `POST /provision` still counts its name as taken. `os`, `relay` and `tags` come from the host tailscaled and are omitted for a device it cannot see: `os` is the peer's OS as tailscale reports it (`macOS`, `iOS`, `windows`, `linux`, `android`); `relay` is the DERP region (`"nyc"`) while the peer is active over a relay, `null` when the path is direct, omitted when the peer is idle (no current path); `tags` the peer's ACL tags, omitted when none. LocalAPI exposes no peer client version, so there is no `version`. Older clients ignore the extra keys. | `internal_error` |
| `POST` | `/provision` | `{ node_name }` | `{ bundle }` (base64 JSON: `control_url`, `auth_key`, `node_name` — small enough for QR) | `invalid_request`, `conflict` (409, name taken or pending), `provision_failed`, `internal_error` |
| `GET` | `/ca` | — | mesh CA PEM (`application/x-pem-file`) | `not_found`, `internal_error` |

`POST /provision` reserves `node_name` for about an hour in `$DADI_STATE_DIR/pending-nodes.json` so two setup codes cannot claim the same hostname before the node appears in Headscale. `GET /clients` merges those reservations (as `pending: true`) and drops them once Headscale lists the same name. On the appliance it also enriches `online` / IPs from the host `tailscaled` LocalAPI (Headscale control-plane "online" goes false off-LAN even while DERP still works). The setup QR omits the mesh CA (size); provision still fails if the CA is missing. Thaali installs trust after join via `GET /ca`.

`GET /status` returns host meters (`cpu`, `memory`, `gpu`, `disk` for the state volume, `disks` for each physical drive with a mounted filesystem), module health, and `"errors": []` under Docker — searchable errors live at `GET /logs`.

#### Browser availability and shutdown

The browser is a subsystem Nas can run without. If it cannot start (a damaged `tree.json`, an unusable profiles directory, no Chromium launcher) Nas logs `web_unavailable` with the cause and keeps serving terminals, files, provisioning, status and updates; every `/web/...` route answers 503 `web_unavailable` naming the cause, and no browser helper kit is registered. Required configuration (`WEB_RTC_UDP_PORT`, `WEB_RTC_INTERFACES`, `BROWSER_CGROUP`) is still validated at start and stops Nas loudly; the shipped `nas.service`, `docker-compose.yml` and `.env.example` provide it. A WebRTC bind that fails (for example `tailscale0` has no address yet) degrades only WebRTC: it is logged `web_rtc_unavailable`, offers answer 503 `web_unavailable`, and the bind is retried in the background, 5 s doubling to 5 min. `nas.service` is ordered `After=` and `Wants=` `dadi-tailscale.service` so the interface normally exists first. Nothing in `service/web` exits the process.

At SIGTERM Nas stops starting browsers (`web_unavailable`), freezes live tabs so their snapshots are on disk, then stops each Chromium (cookie save and quit are each bounded, then the process is killed), all inside 20 s, well under systemd's `TimeoutStopSec`; once that deadline passes it only kills, and the tree file is flushed last.
