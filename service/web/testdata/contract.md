# Web contract (frozen; fields may only be added)

Go types in `../types.go`, `../events.go`, `../media.go`, `../codes.go`; every JSON file here round-trips through them (`contract_test.go`). Errors are `{error: {type, message}}` (`errors.json`). Times are RFC3339 UTC. Optional fields are omitted, never null, except `Workspace.group_id` (null = top level).

## Model
Group (flat) -> Workspace (a profile) -> Tab. All groups and workspaces are ordinary: any can be renamed, moved, reordered and deleted. Nothing is removed for being empty. `order` is a zero-based position within its sibling set: groups; workspaces of one group (or the top level); tabs of one workspace and `pinned` value. Tab `state`: `live|frozen|waking|crashed` plus the `loading` boolean. `expires_at` = `last_active_at` + 36 h, omitted when pinned. Until Chromium exists (later phase) a new tab is `frozen` with `snapshot_version` 0.

## Endpoints
| Method | Path | Body | Success | Errors |
| --- | --- | --- | --- | --- |
| GET | `/web/tree` | | `Tree` | |
| POST | `/web/groups` | `GroupCreate` | 201 `Group` | invalid_request |
| PATCH | `/web/groups/{id}` | `GroupPatch` | `Group` | invalid_request, not_found |
| DELETE | `/web/groups/{id}` | | 204; deletes every workspace in it, their tabs and profile folders | not_found, internal_error |
| POST | `/web/workspaces` | `WorkspaceCreate` | 201 `WorkspaceCreated` | invalid_request, not_found (group) |
| PATCH | `/web/workspaces/{id}` | `WorkspacePatch` | `Workspace` | invalid_request, not_found |
| DELETE | `/web/workspaces/{id}` | | 204; deletes its tabs and profile folder | not_found, internal_error |
| POST | `/web/workspaces/{id}/tabs` | `TabCreate` | 201 `Tab` | invalid_request, not_found |
| GET | `/web/tabs/{id}` | | `TabDetail` (`prompts` is `[]` until prompts exist) | not_found |
| PATCH | `/web/tabs/{id}` | `TabPatch` | `TabPatched` (`reopened` false for in-place edits) | invalid_request, not_found |
| DELETE | `/web/tabs/{id}` | | 204 | not_found |

`name`: trimmed, 1 to 80 characters. `url`: http, https or `about:blank`, at most 2048 characters. `after` must name a tab of the same workspace in the pinned partition the tab lands in; `""` is first. Unknown body fields are `invalid_request`.

Reserved for later phases (shapes frozen here, handlers not yet): `POST /web/tabs/{id}/rtc/offer` (`rtc_offer_request.json`, `rtc_offer_response.json`), prompt answers (per kind, see `events.go`), wake, freeze, navigate, input, stream, snapshot. Error codes `frozen`, `prompt_closed`, `profile_unavailable`, `encoder_unavailable`, `rtc_failed`, `busy` are fixed in `errors.json`.

## Events on `GET /events` (`{type, ...}`, no replay)
| type | Fixture | Rule |
| --- | --- | --- |
| `web_changed` `{rev, at}` | `event_web_changed.json` | Structural commit. Coalesced. Refetch `GET /web/tree` when `rev` is ahead. |
| `tab_state` | `event_tab_state.json` | Replaces the tab's volatile fields (`state`, `url`, `title`, `loading`, `can_back`, `can_forward`, `favicon_url`, `snapshot_version`, `crash_reason`, `expires_at`). Throttled to 250 ms per tab. Does not bump `rev`; carries the current one; a `rev` ahead of the client's means refetch the tree. |
| `tab_prompt` `{tab, prompt}` | `event_tab_prompt_{dialog,beforeunload,auth,file_chooser,passkey}.json` | `prompt` is `{id, kind, created_at, payload}`; payload per kind in `events.go`. `GET /web/tabs/{id}` reconciles. |
| `tab_prompt_closed` `{tab, id, by}` | `event_tab_prompt_closed.json` | `by`: user, task, page, frozen, navigation. |
| `tab_download` | `event_tab_download*.json` | `state`: started, progress, done, failed. |

On reconnect or a `rev` gap a client refetches the tree. A slow subscriber may lose `tab_state` and prompt events (64 buffered; logged `web_event_dropped`) and reconciles the same way. `print`, `resubmit` and `external_protocol` prompts are not in the contract yet: their payloads are not specified; they will be added as new kinds.

## WebRTC and data channels (shapes only)
Channels are pre-negotiated by id: `input` 0 (reliable, client to server), `move` 1 (unordered, `maxRetransmits` 0), `meta` 2 (reliable, server to client). Messages are JSON objects tagged `t`: input channel `down|up|wheel|key_down|key_up|text|viewport` (`datachannel_input.json`), move channel `move` (`datachannel_move.json`), meta `frame|cursor|ready` (`datachannel_meta.json`).
