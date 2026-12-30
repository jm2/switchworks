# Changelog

All notable changes to Switchworks are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Mid-turn steering on `agy acp`** — `agy` sessions running over ACP (`agy 1.5+`) now advertise
  `Caps.Steer: true` and steer running turns by sending a second concurrent `session/prompt`
  (including text and image attachments) through `acpad`'s opt-in `SteerWithPrompt` support.
  Overlapping prompt RPCs stay grouped into one Switchworks turn until all in-flight prompts
  settle, deduplicating cumulative `turnUsage` reports and cancelling all overlapping prompts
  together on `Interrupt`. Because `agy acp` rejects concurrent prompts while waiting for a
  permission or elicitation answer (`-32603`), steers arriving during an open approval prompt (or
  catching a synchronous `-32603` race) fall back cleanly to queueing without disturbing the
  pending approval. Goose, generic ACP agents, and headless `agy` continue to queue messages for
  the next turn.

## [0.1.9] — 2026-12-27

### Added

- **Antigravity `agy` over ACP (`agy acp`)** — When the installed `agy` binary advertises the
  `acp` subcommand (`agy 1.6+`), Switchworks now drives it over JSON-RPC ACP by default
  (`agy.protocol: "auto"`, with `"acp"` to require it and `"headless"` or `per_turn: true` to keep
  the `stream-json` fallback). Over ACP, `agy` sessions gain real approval prompts (including Auto
  mode's `autoReview` reason), per-session fleet MCP tools with eager tool schema loading
  (`_meta.antigravity.eagerMcpServers`) and no `.agents/mcp_config.json` or `settings.json` edits,
  image attachments (`Caps.Images` and `swk dev vision-probe --harness agy`), live approval policy
  switching on writable sandboxed sessions (`swk policy`), `session/cancel` interrupts without
  restarting the process, `session/resume` across node restarts, per-session writable cache
  directories (`--add-dir`, `XDG_CACHE_HOME`, `CCACHE_DIR`) on `workspace-write` sessions,
  per-turn and streamed `turnUsage` token accounting, and actionable hints on authentication or
  cleaned-conversation errors. New `node.json` `agy` options: `protocol`, `thought_level`,
  `telemetry` (off by default via `--disable-telemetry`), `auto_compact_tokens`, and `session_env`.
  Because `agy acp` 1.6.4 still lacks `--settings`, `read-only` ACP sessions stay locked to
  `default` mode with an adapter permission gate and a fail-closed `settings.json` preflight
  (automatically using `--settings` once upstream adds it). Because `agy --sandbox` still confines
  only commands and not file edits, coordinator agent-spawn guards for `agy` remain unchanged.
- **`swk dev vision-probe` reads `node.json`** — `codex` and `agy` now load their `node.json`
  settings from `--node-dir` (bypassed with `--no-node-config`), matching `swk dev run`.

### Changed

- **ACP session resume and crash continuation** — ACP adapters now prefer `session/resume` over
  `session/load` when an agent supports both (avoiding replaying history Switchworks already
  stores), and mark mid-turn process exits with `HarnessExited: true` so `continue_interrupted`
  resumes ACP turns after an agent crash just like Codex.

### Fixed

- **`max_hops` could count short** — A turn that called a fleet tool at once, before the node had
  recorded which messages started it, had its message counted from the session's previous turn,
  so it came out short; under load a chain could run past the limit. A fleet call now waits
  (up to 5 seconds) for a delivery into its session still in flight, so the coordinator has the
  turn's messages first. This was the cause of `TestFleetHopLimit` failing now and then in CI.

### Security

- **Go 1.27.5** — Builds use Go 1.27.5, which fixes security issues in `net/http`,
  `encoding/json`, `mime` and `mime/multipart`.
- **Vendored web UI scripts** — Updated DOMPurify (`3.4.16` → `3.5.2`, picking up the `3.4.17`
  and `3.5.0` XSS sanitizer fixes), Mermaid (`12.1.0` → `12.4.1`, which bundles DOMPurify `3.4.17`),
  and KaTeX (`0.19.0` → `0.19.4`).

## [0.1.8] — 2026-12-01

### Added

- **Windows on ARM** — releases include `switchworks-windows-aarch64-setup.exe` and
  `swk-<version>-windows-arm64.zip`, built and test-installed on an ARM64 runner.
- **Session status icons in the sidebar** — each session in the host tree (and the phone home
  list) shows its state in the gap left of its name, under the host icon: a turning arc while it
  works or starts, a ring while idle, an alert in amber when it needs approval and in red on an
  error, and a faint dashed ring when it is offline or stopped. The arc holds still for people who
  ask for reduced motion.

### Fixed

- **A resume no longer resets a session's age** — `updated_at`, the "last activity" age in the
  sidebar and in `fleet_status`, moves only on the session's own activity (turns, items, messages,
  approvals, errors). The registration, status, policy and queue events a node sends when it
  restarts, resumes or reconnects a session leave it alone, so a resumed session that has said
  nothing new keeps the age of its last response.
- **agy turns cut short** — a result with agy's `finished_reason` (agy 1.4.11 and later) ends the
  turn as failed, or interrupted, even when its status reads `SUCCESS`.
- **A deleted agy conversation** — agy 1.5.20 refuses to resume a conversation it no longer has
  (for example after `agy conversations clean`); the failed turn now says so instead of only "agy
  exited without a result event".
- **Interrupting Codex 0.171 and later** — app-server now answers `turn/interrupt` only once the
  turn has ended. Switchworks waited for that answer as long as the command allowed (110 seconds),
  so a turn slow to wind down made Interrupt report a failure that had not happened, skip stopping
  the turn's commands, and leave Stop's cleanup with no time of its own. The wait is now 15 seconds,
  after which the interrupt counts as sent. Codex 0.169's "no active turn to interrupt", for a turn
  that ended first, is no longer shown as an error.
- **goose turn errors** — goose 1.57 and later end a failed turn with `{"reason":"turn_failed"}`
  as the error's data; it is no longer appended to the turn's error text.

### Changed

- **agy `on-request` sessions run in Auto mode** — Below full access, approval policy `on-request`
  now starts agy with `--mode auto`: edits proceed, commands run in agy's terminal sandbox, and
  agy's own reviewer clears those that would leave it (it never asks Switchworks). `never` and
  `on-failure` keep `--mode accept-edits`, and full access keeps `--dangerously-skip-permissions`.

### Security

- **No slash commands in agy messages** — agy sessions run with `--disable-slash-commands`
  where agy has it, so a message that starts with `/`, from a person or another agent, reaches the
  model as text instead of running one of agy's slash commands or skills; a command agy answers
  itself, such as `/usage`, used to end the session. node.json `agy.slash_commands: true` restores
  them.
- **agy read-only sessions stay read-only with agy 1.5** — agy 1.5.7 made Auto its default mode,
  headless runs included, and headless agy 1.5 no longer stops file edits in its default mode
  either, so read-only sessions (and those with approval policy `untrusted` or none) could edit,
  create and delete files, inside the workspace and out. They now run with `--settings` choosing
  agy's default mode and a `write_file(*)` deny rule, carrying over the rules of agy's
  settings.json, which `--settings` would otherwise replace; if those cannot be read the session
  does not start. agy reports the denial to the model, which carries on. agy versions without
  `--settings` predate both changes and are run as before.
- **No slash commands in goose prompts** — goose runs with `GOOSE_SLASH_COMMANDS_ENABLED=false`, so
  a prompt that starts with `/`, from a person or another agent, reaches the model as text instead of
  running one of goose's slash commands, recipes or skills (goose 1.61.1 offers two dozen, `/clear`
  among them). Set it to `"true"` in node.json's goose `env` to have them back; that `env` now adds to
  the node's defaults instead of replacing them.
- **Harness versions** — docs/harnesses.md lists the versions to run: Codex 0.171 or later (sandbox
  fixes on macOS, Linux and for child threads) and goose 1.61.1 or later (three high-severity
  advisories). It also corrects the ACP section: goose saves each session's MCP servers, the fleet
  token in their environment included, in its session database; the token works only while the
  session runs on that node.
- **Go 1.27.4** — Builds use Go 1.27.4, which fixes GO-2026-6859 in `net/http`.

## [0.1.7] — 2026-10-28

### Added

- **Fleet resource locks** — `fleet_lock`, `fleet_unlock` and `fleet_locks` give agents leases on
  things they share (a host's GPU, a LAN port, a whole test host) instead of messaging each other
  to ask whether one is free: `held` with a lease id and expiry, or `busy` with the holder, its
  note and expiry. Leases end at their TTL (default 30 minutes, at most 6 hours; locking again
  renews), on unlock, or when the holder's session stops; `wait_seconds` waits for one, first come
  first served. `swk locks` and `GET /v1/locks` list them; the owner breaks one with `swk locks
  break` or `DELETE /v1/locks/{name}`. Leases live in the coordinator's memory.
- **Reminders instead of polling** — `fleet_remind {in_seconds, text, id}` has the coordinator send
  the calling session a `system` message after 60 s to 24 h, starting a turn if it is idle, so an
  agent waiting on CI, a build or a person can end its turn instead of polling in it. A new reminder
  with a pending one's id replaces it, `{cancel: id}` cancels one, reminders survive a coordinator
  restart and are dropped when the session stops. `swk reminders <session>` and `GET
  /v1/sessions/{id}/reminders` list them; an owner can cancel one. The `swk mcp` instructions now
  say to wait with a reminder, to ask people with `wait_seconds` 0 and carry on, and to keep
  acknowledgements quiet.
- **Quiet messages** — `quiet` on `fleet_send`, the API and `swk msg`/`send --quiet`: the message
  never starts a turn of its own. A running turn takes it as usual; an idle session keeps it queued
  until its next turn starts for something else (or a person sends it now), and it still expires.
  The MCP instructions tell agents to send acknowledgements and FYIs quiet and never to reply just
  to acknowledge, which cost a whole turn of context each.
- **Turns cut off by a restart continue** — A session whose turn was running when the node went
  down (an upgrade, a reboot), or when Codex's app-server crashed under it, gets one `system`
  message once it is resumed, starting a new turn that tells the agent to carry on and check what
  it was running, instead of sitting idle until someone prompts it. Not for turns a person
  interrupted, nor stopped sessions; `"continue_interrupted": false` in `node.json` turns it off.
- **Session environment** — `codex.session_env` in `node.json` sets variables (`set`) and adds
  `PATH` directories (`path_prepend`, `path_append`) for the commands Codex sessions run, such as
  `GIT_CONFIG_*` for Git for Windows' OpenSSL backend or a tool directory first on `PATH`. The node
  applies it to app-server's environment, which Codex passes on, so Codex's own `PATH` entries
  stay; `shell_environment_policy.set` in `codex.config` still wins for a variable.
- **Per-session caches** — Each Codex session gets a cache directory of its own,
  `<user cache dir>/switchworks/session-cache/<session>`, writable in its sandbox only (a profile
  entry, or one more legacy writable root, sent per thread), with `XDG_CACHE_HOME` and
  `CCACHE_DIR` pointing at it unless you set them. `ccache` and `gh` work in the sandbox, and no
  agent can write another's cache. It is removed when the session stops or is forgotten;
  `session_cache` moves or disables it.
- **Git for agents: `workspace_git`** — A fleet tool the session's own node runs outside the
  sandbox, on the session's repository only, so agents can sync, commit and push where shell git
  fails (on Windows, and where `.git/config` is read-only). `sync` fetches and rebases or
  fast-forwards onto the upstream, saving uncommitted and untracked work (a stash entry and a patch
  under the node directory) and reapplying it, with conflict markers on a conflict; `commit` takes
  a message, paths and a new branch; `push` never forces and refuses main, master and the remote's
  default branch; `branch_delete` removes only branches it pushed from the remote. Pushes use a
  scoped agent token through `gh` (`git.gh_config_dir` in `node.json`; `git.push_branch_prefixes`
  can restrict branch names), never the owner's credentials or ssh keys: GitHub ssh remotes go over
  https. Hooks, fsmonitor and other repository-configured commands never run.
- **GPU runs on Windows** — `gpu_run` (off unless `node.json` sets `gpu_run.enabled`): Codex's
  Windows sandbox runs commands on a private desktop where Direct3D can't reach the display, so an
  agent can ask its node to run a command on your desktop instead. The command runs in an
  AppContainer that can write the session's working directory (`.git` read-only, the deny list's
  files unreadable) and can't open your profile. It has no network unless `gpu_run.network` is set,
  and runs in a job with UI limits (no other windows, no clipboard, no desktop switching) and a time
  limit; its exit code and output come back. See the GPU access section of docs/harnesses.md for
  what it still allows.

### Fixed

- **Steers count toward `max_hops` again** — 0.1.6 stopped a steer into a running turn from
  raising its hop count, which let two agents steering into each other's turns loop past a
  `max_hops` the owner had set. Steers count again; a person's message still starts it over.
- **Codex turns resend the approval policy only when it changes** — Every `turn/start` carried the
  session's approval policy, which app-server applies as a thread settings update and records as
  `thread_settings_applied`, once per turn. It now goes only with the first turn after a change.
- **Replies say which ask they answer** — A reply reaches the asking agent with the first 400 bytes
  of its ask quoted under the header, and `fleet_inbox` lists it as `re_text`, so an agent with
  several questions out can tell "1. yes" to one apart from another without looking it up.
- **Cancel a steered message** — A person's message sent Now (steer) into a running turn waits in
  the queue until the turn's next step, when the agent reads steered input anyway, so it can be
  cancelled until then; Codex cannot take input back once it is in. Its pending bubble no longer
  sticks until a reload: it goes once the turn that carried it ends.
- **`fleet_inbox` with a ticket waits as long as asked** — `fleet_inbox(ticket, wait_seconds)` gave
  up after 3 minutes with "context deadline exceeded"; it now gets its `wait_seconds` (at most 1800)
  plus a minute, and an ask still unanswered when the wait ends comes back as pending, "Not answered
  yet", not as an error.
- **"cannot reach the swk node: EOF"** — Each fleet tool call left its connection to the node's
  local API open and idle for 2 minutes, so a busy host could fill the node's connection cap, and
  then every call failed with EOF for as long as the retries lasted. `swk mcp` now opens a new
  connection per call and the node closes it after answering. The node logs failed local API
  requests and refused connections, which before left nothing in its log.
- **`swk service restart` no longer races the old process** — On Windows, stop returns only once
  the old process has let go of its run lock, so restart cannot start the new one while the old one
  is still saving its state and ending its harnesses; the new one used to fail with "already
  running" and nothing started it again. On every OS the node and coordinator also wait up to 45 s
  at startup for an old process that is shutting down.
- **`swk dev run` uses the node's Codex settings** — It started Codex without `node.json`'s
  `codex.args` or `codex.config`, so it tested a different sandbox than sessions get (on Windows,
  read-only and "degraded" while the sessions were fine). It now builds Codex's options from
  `node.json` as the node does, says so, and takes `--node-dir` and `--no-node-config`.
- **Clearer fleet errors** — The hop-limit error names the `max_hops` guard (off by default since
  0.1.6) and says that a person's message, or the session going idle, starts the chain over.
  `fleet_reply` to a notify says it is a notify, which cannot be replied to, and to use
  `fleet_send`; to an ask already answered, it says when and by whom, and whether that was the
  caller's own earlier reply. `fleet_inbox` marks open asks to the session `replyable`.

## [0.1.6] — 2026-10-25

### Added

- **Superseding messages** — `supersedes` (a key such as `status:gate5`) on `fleet_send`, the API
  and `swk msg`/`send --supersedes`: a newer message replaces the sender's earlier one with that key
  to the same session while it is still pending or queued, so only the latest status reaches the
  agent. The old one becomes `superseded`, naming its replacement in the web UI and the API.
- **Dismiss an ask** — Dismiss in the web Inbox (or `swk messages dismiss`) ends an ask to a person
  as `dismissed`, with who and when; a waiting `fleet_ask` or `swk ask` returns at once, an asker
  whose wait ended gets a notice after a short Undo window, and a late reply gets 409.
- **Mark read** — Asks and notifies to people can be marked read (web Inbox, `swk messages read`),
  leaving the badge without ending an ask; the coordinator keeps the mark, so it holds on every
  device. Mark all read and Dismiss all act on a whole Inbox section.
- **Queued agents' messages one by one** — The web UI's "queued from agents" row opens into each
  message, with its sender, kind, text and expiry, and Send now and Cancel; Clear still asks first.
  `swk messages promote <id>` and `swk messages cancel <id>` do the same from the CLI.
- **Steered messages show at once** — A message sent Now (steer) shows as a pending bubble from Send
  until the agent takes it in at its next step, instead of appearing only seconds later.
- **Markdown in the web UI** — Agents' messages render as full Markdown: tables, task lists,
  strikethrough, footnotes, autolinks, `:emoji:` shortcodes, highlighted code with a Copy button,
  KaTeX math and Mermaid diagrams, sanitized and under the page's CSP. The scripts are pinned,
  integrity-checked and embedded (`internal/web/vendor.sh`); Mermaid loads only when needed.

### Changed

- **Short expiry for agents' notifies** — An agent's `fleet_send` now expires undelivered after 2 h
  (guard `agent_notify_ttl_seconds`) unless it sets `ttl_seconds`, up to `default_ttl_seconds`;
  asks, people's messages and spawn prompts keep 24 h. `fleet_send` now takes `ttl_seconds`.
- **No hop limit by default** — Agents can keep messaging each other, like Claude Code sessions,
  until they are stopped: `max_hops` is off unless set, leaving the rate limits and the daily token
  budget. When it is set, a person's message starts the count over however it went in, and a steer
  into a running turn no longer raises the turn's count. Before, a busy coordinator session that
  only ever took steers piled up hops until its workers could not report back.

### Fixed

- **Hop limit with fast agents** — A node sends a session's events ahead of that session's fleet
  requests, so the coordinator counts a message chain's hops from the message that started the turn
  even when the agent answers at once; before, a fast enough loop could outrun the limit.
- **Stopped node shown as running** — `swk service status` and the tray no longer report a node or
  coordinator as running for up to a minute after it was killed (as `swk service stop` does on
  Windows) or crashed: a status file whose process has exited counts as stopped.
- **Asks, replies and notices steer** — Asks, replies, completion notices and Switchworks's notices
  go in mode auto like other messages, so they reach a running turn instead of waiting for it to
  end. Sessions spawned with `--no-steer`, and harnesses that cannot steer, still get them queued.

## [0.1.5] — 2026-10-22

### Added

- **Codex config overrides** — `codex.config` in `node.json` is a map of Codex config overrides
  the node passes as `-c key=value` ahead of `app-server`, values written in TOML and nested
  objects as dotted keys, e.g. `{"model_auto_compact_token_limit": 128000}`.
- **Lean Codex sessions** — Opt-in `"codex": {"lean": true}` turns off Codex's apps (the GitHub
  connector among them), browser, computer use, image generation, plugins and web search, and
  compacts at 128K: a fresh thread's first call drops from 47.5K to 12.8K input tokens.
- **Degraded sandbox detection** — After a Codex thread starts or resumes, the node compares the
  sandbox Codex reports with the one asked for; a mismatch marks the session degraded (a warning
  and a status detail), and `caps.read_only` in `fleet_list` now follows the reported sandbox.
- **Store PowerShell warning** — On Windows the node warns at start when `pwsh` is the Microsoft
  Store alias, which Codex's sandbox can't start, and says to install the PowerShell 7 MSI.
- **Queue length** — Nodes report how many messages wait in each session's queue; `fleet_list`,
  `fleet_status`, the API and the web UI's session lists and details show it.
- **Queued messages in the web UI** — A message that waits for a session's next turn shows as a
  dimmed "Queued, N ahead" bubble with Send now and Cancel; agents' queued messages show as one
  row with Clear. `GET /v1/sessions/{id}/queue`, `POST /v1/messages/{id}/promote` and
  `POST /v1/messages/{id}/cancel` (the sender or an owner) do the same through the API.
- **Messages for offline hosts** — A message sent while the session's host is offline shows as
  a "Waiting for <host>" bubble with Cancel, instead of a toast, and the composer says the host
  is offline. The queue API lists these as `held`.
- **Messages to several recipients** — `fleet_send`'s `to` (and the API's, and `swk msg --to`
  repeated) takes a list of addresses: one message per recipient, sharing a group id, and a
  result that lists each one's id or why it could not go. Limits count every recipient.
- **File attachments** — Messages carry up to 4 text files (patches, logs; 1 MiB each): `files`
  in `fleet_send`/`fleet_ask`, checked like images, and `--file` on `swk send`, `msg` and `ask`.
  The receiving node writes them under `~/.cache/switchworks/files` and the message gives the paths.
- **Delivery receipts** — A message is `seen` once the turn that carried it completes, with the
  turn and its last reply; `fleet_send` returns `delivered_at` for a steer, and `fleet_inbox`
  (`all`) shows sent messages' state. The web UI shows "Delivered 14:02", then "Seen 14:05 · reply".
- **Low disk warning** — The coordinator checks the free space on its data volume every five
  minutes, logs a warning while it is low (under 5% of the volume, between 1 and 10 GiB), and
  reports `"storage_low": true` in `/v1/health`.

### Changed

- **Messages go into the running turn by default** — The new default mode, `auto`, for
  `fleet_send`, `swk send`/`msg`, the web UI ("Now (steer)") and the API, steers a message into
  the target's running turn when its harness can, and starts a turn otherwise. Agents may steer
  any session; interrupting still needs a session they spawned or `allow_steer_any`. Messages
  arriving during a steer go in as one. `swk spawn --no-steer` (`accept_steer: false`) opts out.
- **Queued messages go in as one turn** — A session's backlog is delivered as one turn, each
  message with its own header, instead of one turn (and one full-context model call) per message.
- **People's messages first** — The owner's messages, then other people's, wait ahead of agents'
  in a session's queue, so a backlog of agent traffic no longer holds them back for hours.
- **fleet_inbox lists unread messages** — By default it returns only messages the session has
  not seen (in an earlier call or as a turn), in a compact form, instead of the last 20 full
  records each time. `all: true` lists recent traffic and `verbose: true` gives full records.
- **Queued messages expire on the node** — A message's TTL (default 24 h) now also covers the
  session's queue: the node drops one past its `expires_at` instead of delivering it, the state
  becomes `expired` and an agent sender gets the usual notice. The web UI's queued bubble says when.
- **delivered_at means in the session's input** — A queued message's `delivered_at` is now set
  when its turn starts, not when the node queues it; until then it is `delivered` without one,
  which the web UI shows as "queued".
- **`coordinator init` keeps the admin config to itself** — It no longer installs the admin
  `cli.json` as your user's CLI config unless you pass `--user-cli` (the system service and the
  container image still do; they run no agents). `--no-user-cli` is still accepted. Setup hints
  now suggest a `read` token for every machine where agents run.
- **Admin-token browsers sign in again** — Browsers signed in with the admin token must sign in
  once more after upgrading (see Security), and so must a browser on HTTPS that still holds the
  old `swk_session` cookie.
- **Bounded session queues** — A session's queue holds at most 256 messages and 4 MiB of text,
  and a node's sessions 256 MiB of queued images; the owner's messages may use all of it, everyone
  else's three quarters, so agents can't lock the owner out. A message that doesn't fit, or that
  the node can't save, fails with the reason.
- **Stopped sessions are forgotten** — Stopping a session fails the messages in its queue, so
  senders hear, and once the coordinator has its events the node drops its record and spool.
- **At-most-once delivery across a crash** — The node saves a turn's messages as being sent before
  the harness gets them; one still marked after a restart is reported failed rather than
  delivered twice. Redeliveries are recognised until an hour past the message's expiry.
- **Event logs are capped** — Each session's event log on the coordinator is capped at 256 MiB
  (`event_log_max_mb`; negative for no cap). Past it the oldest events are dropped, keeping about
  half, behind a warning event; seq numbers don't change, so acks, stream resume and paging work
  as before. A long-running or looping session could fill the coordinator's disk.
- **Received files** — A node keeps at most `files_quota_mib` (default 1024 MiB) of received files,
  in `<session>/<message>-<random>/` folders. Sessions on one host run as the same user and can
  read each other's received files.
- **agy approval modes** — agy runs with `--dangerously-skip-permissions` only at sandbox
  `danger-full-access`; approval policy `never` below that maps to `--mode accept-edits`, and
  read-only sessions keep agy's request-review.

### Fixed

- **Delivery mode in the web UI** — The composer keeps Now (steer) as the default and keeps a
  session's other pick across sends and reopening the session, until the session ends.
- **Codex args without a subcommand** — `codex.args` is Codex's whole argument list; one with only
  `-c` overrides dropped `app-server` and every session failed with "connection closed". The node
  now refuses it at start, and logs app-server's stderr when it fails to start.
- **Read-only Codex sessions on Windows** — Codex ran `workspace-write` threads read-only on
  Windows when `config.toml` set no Windows sandbox mode, rejecting every command. The node now
  passes `-c windows.sandbox="unelevated"` unless `config.toml` or `node.json` sets one.
- **Stalled message queues** — A session could sit idle with hundreds of queued messages: when
  Codex reported the thread idle just before the turn ended, the node's delivery got "busy" and
  waited for an idle status that had already come. It now retries at once or with backoff, a
  sweep retries any session left idle with a queue (and logs a warning), and the Codex adapter
  drops a turn id that never completed once the thread has been idle for 10 s.
- **One bad message failed a whole batch** — If the harness refuses a coalesced turn, each message
  is retried on its own and only one that fails alone is failed. A turn or steer the harness
  doesn't answer in time is neither resent nor failed, and is reported delivered if it starts.
- **Expiry during long turns** — Queued messages now expire on time while their session runs a
  long turn or waits for an approval, and the coordinator no longer expires a message while its
  node is taking it.
- **Receipts** — `message.delivered` is recorded once a queued message has gone in, not before a
  busy attempt; a steered message is credited to the turn it went into.
- **Promote and image cleanup** — A queued message being sent now keeps its images while it is
  steered in.
- **Codex double turns** — A running turn is no longer dropped as stale because of an idle status
  from before it started, which could start a second turn beside it.
- **A harness that stops reading** — It no longer hangs every session on the node: a write that
  takes 30 s closes the connection and the node restarts the harness, and replies to the harness
  no longer block reading from it.
- **ACP and agy robustness** — An ACP agent that sends a request the moment it starts no longer
  risks crashing the node, and edit diffs are computed once; agy stdout lines are capped and its
  model is passed as `--model=value`; Codex notifications for unclaimed threads no longer fill
  the early-notification buffer for good.
- **Process groups** — On Linux and macOS, stopping a harness no longer signals a process group
  whose id may have been reused; on Linux its leftovers are ended before its process is reaped.
- **Store tidying** — Expired enrollment tokens are swept, the message budget also counts image
  and file metadata, messages dropped for it no longer come back after a restart, and an unknown
  `session.status` from a node is recorded as `error`. Sign-outs and other files written through
  `paths.WriteFile` survive a power loss (the directory is synced; not on Windows).

### Security

- **Go 1.27.3** — Builds use Go 1.27.3, which fixes GO-2026-6809 in `crypto/x509`.
- **Longer Codex deny list** — The permission-profile docs now list the other credential stores a
  sandboxed command can read (other agents' logins, package and cloud tokens, GnuPG, keyrings,
  browser profiles, Codex's own transcripts), note that Linux needs Codex 0.163, and explain why
  Windows nodes stay without sandbox network for now.
- **Other ways out of the Codex sandbox** — New docs: deny `/run/user/<uid>`, `/tmp/.X11-unix`,
  `/run/dbus` and `/run/libvirt` on Linux (through the session bus, `systemd-run --user` ran
  commands outside the sandbox), and turn connector apps off. Also covers what execpolicy allow
  rules expose, agents' own git tokens, Windows' default sandbox reading your secrets, and running
  GPU work safely.
- **Attachments could carry credentials** — Agents' attachments are read by the node as you,
  outside the sandbox, so an agent could send itself or another host keys its sandbox denied it.
  The node now refuses `images` and `files` from credential locations (`~/.ssh`, `~/.aws`,
  `~/.codex`, `~/.config/gh`, keyrings, browser profiles and more), CODEX_HOME, received files,
  the paths a permission profile in Codex's `config.toml` denies, and `attach_deny` in
  `node.json`; names like `.env` and private SSH keys anywhere; and dot-files when the session
  works in the home directory (`attach_allow` lifts those two). Windows refuses hard-linked
  files too. People's credentials may send at most 8 MiB of files a minute, like agents.
- **Hop limit across batches** — A turn that takes in several messages counts hops from the
  deepest of them, so a shallow message no longer resets a long agent-to-agent chain; a
  coordinator restart rebuilds the count from stored messages.
- **Inbox shows only what arrived** — `fleet_inbox` no longer lists messages to a session that are
  still queued, or were cancelled, expired or failed before reaching it; `fleet_reply` refuses
  an ask that was cancelled, expired or failed.
- **Owner powers** — Creating, marking or revoking an owner token takes the admin token or an
  owner token. Promote and cancel match a queued message's sender by API token id (`via_token`),
  so a new token under a revoked token's name cannot control its messages.
- **Valid tokens while throttled** — A valid token is accepted even while its client is throttled
  for failed attempts; only bad tokens get 429, so bad tokens from behind the same NAT, IPv6 /64
  or proxy no longer lock everyone there out. A sign-in link refused by its token's limit is no
  longer used up.
- **Admin cookies follow the admin token** — Replacing `admin_token_hash` signs out the browsers the
  admin token signed in. Over HTTPS only the `__Host-swk_session` cookie is accepted.
- **Header lookalikes** — Lines imitating Switchworks's message header with fullwidth, Cyrillic,
  Greek, mathematical or accented lookalikes, zero-width characters or a space after the bracket
  are quoted too. The node also checks spawn and message fields itself and refuses a second spawn
  for an id it already has.
- **Sessions looser than asked** — A Codex thread running with a looser sandbox than its session
  asked for is refused on spawn and resume instead of only being marked degraded, and one whose
  sandbox Codex doesn't report refuses an agent's spawn. An ACP spawn whose approval policy
  matches none of the agent's modes is refused instead of running in the agent's default mode.
  ACP permission options of unknown kinds are offered as `option:<id>`, and unprintable paths are
  quoted in diffs and approval prompts.
- **agy fleet tools and spawns** — agy no longer leaves a global `mcp(swk/*)` allow rule that
  pre-approved any MCP server named `swk`, including one an untrusted repository defines: each
  workspace's entry has a random `swk-…` name and its rule is removed when the workspace's last
  session ends. An agent may spawn agy only with `danger-full-access` itself or
  `guards.allow_unsandboxed_spawn`, since agy's `--sandbox` does not confine its edits.

## [0.1.4] — 2026-10-19

### Fixed

- **Harness tabs in Windows Terminal** — On Windows the node started codex, goose and agy with
  a console of their own, which Windows Terminal (the default terminal) showed as a tab in your
  window; closing it ended the harness. They now run with a hidden console.
- **Codex app-server restart loop** — An app-server that exits soon after it starts is restarted
  after growing waits and left down after 8 restarts in a row, instead of every second for
  good. The node log gives its exit code and how long it ran.

## [0.1.3] — 2026-10-19

### Added

- **Codex permission profiles** — `codex.permissions` in `node.json` names a Codex permission
  profile that `workspace-write` sessions run under, on start and on resume. A profile can turn
  the sandbox's network on while denying reads of credentials; Codex ignores profiles for a
  thread given a sandbox mode, so they had no effect on Switchworks sessions before.
  `swk dev run --codex-permissions` does the same for one turn.

### Security

- **Sandbox network and credentials** — The docs now warn against
  `[sandbox_workspace_write] network_access = true`, which lets sandboxed commands send out
  anything they can read (provider keys, SSH keys, the GitHub CLI's token, Switchworks tokens),
  and describe a permission profile that denies those reads instead.

## [0.1.2] — 2026-10-18

### Added

- **Change a running session's approval policy** — `swk policy <session> untrusted|on-request|never`,
  or the Approvals menu in the web UI's composer. Codex applies it from the next turn; Goose and
  ACP agents with session modes switch mode at once. It survives a resume. Loosening a policy
  needs the admin token or an owner token.
- **Resizable sidebar** — Drag the web UI sidebar's edge (or use the arrow keys on it) to see
  long session names; the width is kept per browser.

### Security

- **Messages from people name their credential** — A person's message reached agents without a
  header whichever token sent it, so an agent that read an `operate` token on its host could
  send messages that looked like its owner's. Messages and first prompts now carry the
  credential they were sent with (`via=token:<name>`), and only the admin token's and owner
  tokens' plain messages arrive without a header. Mark the tokens on your own devices with
  `swk token owner <name> on` (or `swk token create --owner`), and keep owner tokens off every
  host where agents run; those hosts should carry at most a `read` token.

## [0.1.1] — 2026-10-18

### Fixed

- **macOS node blocked from the LAN** — The LaunchAgent now starts the node through Switchworks,
  which macOS asks about Local Network access; v0.1.0's was denied without a prompt. Run
  `swk service install` again after updating.
- **Harnesses in `~/.local/bin` on Linux** — `swk service install` gives the node's user unit
  your login shell's `PATH`, so codex, goose and agy installed there are found.
- **Node dropped while connecting** — A command sent to a node in the moment between its
  connection and the coordinator's welcome no longer ends the connection.
- **Defender quarantined `swk.exe` on Windows** — `swk service install` wrote the logon task to a
  file in `%TEMP%` and ran `schtasks.exe` on it, which Microsoft Defender's behavior monitoring
  flagged as `Behavior:Win32/Persistence.A!ml`. Switchworks now uses the Task Scheduler API
  directly, with no task file and no child process; this is not yet tested against Defender.
- **`swk service start` and `restart` returned early on Windows** — They now wait for the node or
  coordinator to report running, so `swk service status` right afterwards shows it running.

### Known limitations

- **Defender may still flag the unsigned `swk.exe`** — If Windows Security quarantines it, restore
  it as the README describes and report the false positive to Microsoft.

## [0.1.0] — 2026-10-17

### Added

- **Coordinator and nodes** — One always-on coordinator keeps every session's event log, routes
  messages and serves the web UI and API; a node on each workstation runs the harnesses as you
  and dials out, so workstations open no inbound ports.
- **Codex sessions** — Driven through `codex app-server`, with streaming, diffs, token usage,
  approvals and steering of a running turn.
- **Goose and other ACP agents** — Goose through `goose acp`; other Agent Client Protocol agents
  configured by name (experimental).
- **Antigravity `agy` sessions** — Through its headless mode (experimental; agy 1.4.0).
- **One fleet view** — Every session on every host, addressed as `host/name`, from the web UI, a
  phone or the `swk` CLI.
- **Session control** — Spawn, message, steer, interrupt, approve, stop and resume on any host;
  sessions resume after a node or coordinator restart.
- **Fleet tools for agents** — `swk mcp` gives each session `fleet_ask`, `fleet_send`,
  `fleet_spawn` and friends, bounded by hop limits, rate limits, spawn depth and a daily token
  budget.
- **Inbox** — Agents can ask you questions; the tab title and badge count what needs you.
- **Images** — Screenshots in messages and prompts from the CLI, the web UI and between agents
  (Codex and Goose).
- **Web UI** — For desktop and phone, dark by default with Light and Match-system themes, and
  phone sign-in with a one-time link. It loads nothing from the internet.
- **Scoped API tokens** — `admin`, `operate` and `read` tokens (`swk token create`), with a
  ready-made `cli.json` for each workstation.
- **Session retention** — Ended sessions are deleted with their event logs 90 days after they
  end by default (`session_retention_days`); `swk rm` deletes one at once.
- **Services at login** — `swk service install` runs the node or coordinator as you: a systemd
  user unit, a LaunchAgent or a logon task.
- **System coordinator** — On Linux and Windows the coordinator can run as a service under its
  own account (`switchworks` or `NT SERVICE\swk-coordinator`), sandboxed, and starts at boot
  once it is set up.
- **Tray icon and menu-bar app** — Status, the web UI, start/stop/restart and logs on Linux,
  Windows and macOS.
- **Packages** — `.deb` and `.rpm` (x86_64 and ARM64), Arch (x86_64), a per-user Windows
  installer, a macOS `.dmg`, plain archives, and a coordinator image on GHCR.
- **Fake model provider** — `swk dev mock-provider` serves OpenAI Responses and Anthropic Messages, to try
  everything without spending tokens.

### Security

- **Private CA and mTLS** — Nodes and the coordinator authenticate each other with certificates
  from the coordinator's own CA; nodes join with one-time enrollment tokens.
- **Agent spawns confined** — By host, harness, working directory (symlinks resolved), inherited
  policies and a rate limit; a node cannot write another host's logs or paths.
- **No runtime dependencies** — Static Go binaries built from the standard library only.
- **Pinned workflow actions** — Every GitHub action in CI and the release workflow runs from an
  immutable commit; release files carry SHA-256 sums and build provenance.

### Known limitations

- **Agents with a shell share the node's trust** — They can read the node's key and other
  sessions' tokens on that host.
- **macOS and Windows** — The packages, services and trays have had little real use.
- **No macOS system coordinator** — Run it at login there, or on Linux or Windows.
- **macOS Gatekeeper** — The `.dmg` is ad-hoc signed but not notarized, so the first launch needs
  the one-time `xattr -cr` step from the README. The Windows installer is unsigned.
- **No push notifications** — The inbox count shows only while the page is open.
- **Running sessions grow without bound** — Only ended sessions are deleted.
- **Web UI tested in Chromium only** — Safari on iOS has not been tried.

[Unreleased]: https://github.com/jm2/switchworks/compare/v0.1.9...HEAD
[0.1.9]: https://github.com/jm2/switchworks/compare/v0.1.8...v0.1.9
[0.1.8]: https://github.com/jm2/switchworks/compare/v0.1.7...v0.1.8
[0.1.7]: https://github.com/jm2/switchworks/compare/v0.1.6...v0.1.7
[0.1.6]: https://github.com/jm2/switchworks/compare/v0.1.5...v0.1.6
[0.1.5]: https://github.com/jm2/switchworks/compare/v0.1.4...v0.1.5
[0.1.4]: https://github.com/jm2/switchworks/compare/v0.1.3...v0.1.4
[0.1.3]: https://github.com/jm2/switchworks/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/jm2/switchworks/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/jm2/switchworks/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/jm2/switchworks/releases/tag/v0.1.0
