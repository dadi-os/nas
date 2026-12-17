# Web contract (frozen; fields may only be added)

Go types in `../types.go`, `../events.go`, `../media.go`, `../codes.go`; every JSON file here round-trips through them (`contract_test.go`). Errors are `{error: {type, message}}` (`errors.json`). Times are RFC3339 UTC. Optional fields are omitted, never null, except `Workspace.group_id` (null = top level).

## Model
Group (flat) -> Workspace (a profile) -> Tab. All groups and workspaces are ordinary: any can be renamed, moved, reordered and deleted. Nothing is removed for being empty. `order` is a zero-based position within its sibling set: groups; workspaces of one group (or the top level); tabs of one workspace and `pinned` value. Tab `state`: `live|frozen|waking|crashed` plus the `loading` boolean. `expires_at` = `last_active_at` + 36 h, omitted when pinned. A tab created through the API is opened at once; a record without a page is `frozen`.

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
| DELETE | `/web/tabs/{id}` | | 204; forced close (`Target.closeTarget`, no beforeunload) and removal | not_found |
| POST | `/web/tabs/{id}/navigate` | `TabNavigate` (`tab_navigate_url.json`, `tab_navigate_action.json`): exactly one of `url`, `action` (back, forward, reload, stop) | 204 | invalid_request, not_found, frozen, profile_unavailable |
| POST | `/web/tabs/{id}/close` | | 204 when closed; 202 `TabDetail` when a beforeunload prompt (or a page that does not answer within 2 s) keeps it open | not_found |
| POST | `/web/tabs/{id}/freeze` | | `Tab` (frozen, snapshot taken; a frozen tab is returned as is) | not_found, busy |
| POST | `/web/tabs/{id}/wake` | | `Tab` (live; starts the workspace's Chromium) | not_found, busy, profile_unavailable |
| GET | `/web/tabs/{id}/snapshot` | | `image/jpeg`, `ETag` = `snapshot_version` | not_found |
| POST | `/web/tabs/{id}/prompts/{pid}` | `PromptAnswer` by kind (below) | 204; a user answer is a takeover | invalid_request, prompt_closed |
| GET | `/web/tabs/{id}/stream` | query `fps` 1-30 (5), `width` 320-1920 (960), `kbps` 100-8000 (600) | `video/h264`, chunked | invalid_request, not_found, frozen, stream_limit, encoder_unavailable, internal_error |
| POST | `/web/tabs/{id}/input` | `InputRequest` (`input_request.json`) | 200 `InputAck` (`input_ack.json`) | invalid_request, not_found, frozen |
| PUT | `/web/tabs/{id}/viewport` | `Viewport` (`viewport_request.json`) | 204 | invalid_request, not_found, frozen |
| GET | `/web/tabs/{id}/snapshot?live=1` | | `image/jpeg` of a live tab now, `Cache-Control: no-store`, `X-Snapshot-At` | not_found, frozen |

Additions after the freeze (Phase 2A): `Workspace.permissions` (name to `granted`/`denied`, omitted when empty, replaced as a whole by `PATCH /web/workspaces/{id}` `{permissions}`; names are CDP permission types; unnamed ones are denied) and the endpoints above. `POST /web/workspaces` with `url` and `POST .../tabs` now open the tab (`live`, or an error and nothing created: `busy` 409 when memory cannot be made, `profile_unavailable` 502).

`name`: trimmed, 1 to 80 characters. `url`: http, https or `about:blank`, at most 2048 characters. `after` must name a tab of the same workspace in the pinned partition the tab lands in; `""` is first. Unknown body fields are `invalid_request`.

Additions after the freeze (Phase 2B): `Tab.user_touched_at` (RFC 3339, omitted until a person has driven the tab: a click, key, navigation, prompt answer or viewport change; written at most every 10 s without a revision change). `Tab.attached` entries carry the status of the helper task holding the tab (`working`, `paused`, `idle`, `asking`, `asleep`).

Reserved for later phases: `POST /web/tabs/{id}/rtc/offer` (`rtc_offer_request.json`, `rtc_offer_response.json`) and the passkey prompt answer. Error codes `frozen`, `prompt_closed`, `profile_unavailable`, `encoder_unavailable`, `stream_limit`, `rtc_failed`, `busy` are fixed in `errors.json`.

### Prompt answers (Phase 4)
One body, `PromptAnswer`; the prompt's kind says which fields apply and any other field is `invalid_request` (the prompt stays open). `dialog`, `beforeunload`: `{accept, text?}` (`prompt_answer.json`). `auth`: `{username, password}` (`prompt_answer_auth.json`) or `{cancel: true}` (`prompt_answer_auth_cancel.json`). `file_chooser`: `{paths: [...]}` or `{cancel: true}` (`prompt_answer_file_chooser*.json`); a path is an absolute box path to an existing regular file inside the home folder, one path unless the payload says `multiple`, otherwise `invalid_request`. `auth` and `file_chooser` prompts are raised on `tab_prompt` like the others; `auth` is raised for HTTP authentication challenges of documents and frames, `file_chooser` for every file input a page opens (`accept` lists the input's `accept` attribute entries, empty when it has none). A navigation command (`navigate` with a URL, or reload) that a pending auth prompt keeps from committing returns 204 as soon as the prompt is raised.

### Stream (Phase 4)
`GET /web/tabs/{id}/stream` is one long response of Annex B H.264, constrained baseline: an access unit delimiter before every frame, SPS and PPS before every keyframe, the first frame a keyframe. It follows the viewport last set by `PUT .../viewport` (or `viewport` input) and is encoded at most `width` wide. A tab is streamed only while someone watches; a static page sends one small frame about every 2 s so a client that treats silence as a stall keeps seeing it alive, and a changed page sends a frame within one screencast tick. A new viewer, a viewport change or a lower `fps`/`width`/`kbps` from another viewer restarts the shared encoder, so the stream continues on a keyframe with the same parameter sets. At most 2 tabs are streamed at once: a third gets `stream_limit` (429) until one stops. The response ends, and the client reconnects, when the tab freezes or closes (reconnecting then gets `frozen`), when the viewer cannot keep up with the stream, or when the encoder fails (`web_stream_failed`).

### Input (Phase 4)
`POST /web/tabs/{id}/input` takes `{events: [...]}`, 1 to 256, the data-channel messages of `datachannel_input.json` and `datachannel_move.json` (`t`, `seq`, `ts`, pointer `x`/`y` as fractions of the tab viewport clamped to 0..1, `button`, `buttons`, `click_count`, `delta_*`, `modifiers`; `key`, `code`, `key_code`, `text`; `text` commits text; `composition` sets the uncommitted IME text with `selection_start`/`selection_end`; `viewport` is `PUT .../viewport`). A batch with an invalid event applies nothing. Events are replayed in order on the tab's page; of consecutive moves only the last is sent, consecutive wheels at one point add up, and a move that arrives while another request is writing replaces any move still waiting. The answer is 200 `{ack_seq}`: the highest `seq` of the batch, once Chromium has applied it. Any event other than `move` and `viewport` is a takeover of the tab; moves and watching are not. The tab's stage timings (request received, written to Chromium, first screencast frame, fed to the encoder, first output, first byte sent) are logged as `web_input_stages` for the first discrete event of each batch while the tab streams.

`PUT /web/tabs/{id}/viewport` sets the emulated size `width` x `height` (100 to 7680 by 100 to 4320) at `dpr` (0.5 to 4); it is a takeover and restarts a running stream.

## Events on `GET /events` (`{type, ...}`, no replay)
| type | Fixture | Rule |
| --- | --- | --- |
| `web_changed` `{rev, at}` | `event_web_changed.json` | Structural commit. Coalesced. Refetch `GET /web/tree` when `rev` is ahead. |
| `tab_state` | `event_tab_state.json` | Replaces the tab's volatile fields (`state`, `url`, `title`, `loading`, `can_back`, `can_forward`, `favicon_url`, `snapshot_version`, `crash_reason`, `expires_at`). Throttled to 250 ms per tab. Does not bump `rev`; carries the current one; a `rev` ahead of the client's means refetch the tree. |
| `tab_prompt` `{tab, prompt}` | `event_tab_prompt_{dialog,beforeunload,auth,file_chooser,passkey}.json` | `prompt` is `{id, kind, created_at, payload}`; payload per kind in `events.go`. `GET /web/tabs/{id}` reconciles. |
| `tab_prompt_closed` `{tab, id, by}` | `event_tab_prompt_closed.json` | `by`: user, task, page, frozen, navigation. |
| `tab_download` | `event_tab_download*.json` | `state`: started, progress, done, failed. |
| `tab_meta` | `event_tab_meta.json` | What the RTC `meta` channel carries, for the stream path (Phase 4). Published only while the tab has a stream viewer: once when a viewer joins, then when `cursor` (CSS cursor name under the pointer; `url()` cursors report their fallback keyword; `auto` over a link or text field reports `pointer` or `text`), `scroll_x`/`scroll_y`, `scale`, `viewport`, `ack_seq` (highest input `seq` applied) or `frame_seq` changes, at most every 100 ms with the latest values. A hint, not state: the picture is the truth, and it is not replayed on reconnect. |

On reconnect or a `rev` gap a client refetches the tree. A slow subscriber may lose `tab_state` and prompt events (64 buffered; logged `web_event_dropped`) and reconciles the same way. `print`, `resubmit` and `external_protocol` prompts are not in the contract yet: their payloads are not specified; they will be added as new kinds.

## WebRTC and data channels (shapes only)
Channels are pre-negotiated by id: `input` 0 (reliable, client to server), `move` 1 (unordered, `maxRetransmits` 0), `meta` 2 (reliable, server to client). Messages are JSON objects tagged `t`: input channel `down|up|wheel|key_down|key_up|text|viewport` (`datachannel_input.json`), move channel `move` (`datachannel_move.json`), meta `frame|cursor|ready` (`datachannel_meta.json`).
