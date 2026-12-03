# Decision log

## Current decisions

| Decision | Current choice | Status | Revisit when |
|---|---|---|---|
| Language | Go 1.26 (`go 1.26.0`, toolchain 1.26.11) | Settled | Measured blocker only |
| Model protocol | OpenAI-compatible HTTP | Settled | Required feature unavailable |
| PicoClaw reuse | Native `read_file`/`list_dir`; no import | Settled by the M0 spike | Upstream honours `ctx` and bounds `list_dir` |
| Router | Rules + keyword match over fixed tool profiles | Partly built: no ranking yet | Bilingual accuracy insufficient |
| Memory | Bounded in-memory history | Built | Real use demonstrates persistence need |
| Tool calls | Native structured calls | Verified on the reference backend | Server/template compatibility failure |
| Concurrency | Single inference turn | Built | Measured workload demands more |
| Execution policy | Read-only by default | Built | Explicit write use cases and safety design |

## M0 evidence

### PicoClaw v0.3.1 import: rejected (2026-11-25)

Source: [`spikes/picoclaw`](../spikes/picoclaw). Data:
[footprint](../benchmarks/results/m0-picoclaw-footprint.json),
[Linux checks](../benchmarks/results/m0-picoclaw-checks-linux.json),
[Windows checks](../benchmarks/results/m0-picoclaw-checks-windows.json),
[licenses](../benchmarks/results/m0-picoclaw-licenses.csv).

| Criterion | Threshold | Result |
|---|---|---|
| Stripped linux/amd64 binary | <= 60 MiB | 10.7 MiB (reference program using `os.Root` and `net/http`: 5.8 MiB). Pass |
| Idle RSS | <= 64 MiB | 14.1 MiB after 60 s (probe process, not a full agent). Pass |
| Traversal, absolute paths, symlink escape | denied | Pass |
| Read byte cap | enforced | Pass |
| Directory listing | bounded | **Fail**: all 5000 entries returned. The wrapper caps the output, but only after the full read |
| Cancellation | honoured | **Fail**: reading a FIFO with a 200 ms deadline had not returned after 2 s |
| Invalid arguments | rejected | Upstream accepts unknown fields, and a numeric `path` in `list_dir` silently lists the root. Our executor's schema validation would reject both first |
| Error text | no host paths | Pass for a missing file; an absolute-path denial echoes the path the caller supplied |

The FIFO case matters because a wrapper can return early but cannot stop the
blocked goroutine, and checking the file type first races with upstream's own
open. Fixing it means reimplementing the open, which the plan set as the limit.

Cost was not the obstacle, contrary to what the plan anticipated: 29 PicoClaw
packages (including `providers`, `auth`, `memory`, `routing`) and 33 modules are
linked, yet size and RSS stay well inside the thresholds. This satisfies G05
through its documented-fallback path. License names come from text matching and
need review before any release that links these modules.

### Reference backend compatibility (2026-11-25)

Data: [m0-llm-compat.json](../benchmarks/results/m0-llm-compat.json).

| Check | Result |
|---|---|
| llama.cpp | b12274-202c1a229, template reports tool support |
| Native tool call and round trip, ES and EN | Pass, with call IDs and grounded answers |
| Tools offered on a plain greeting | Not called |
| Reasoning off | Pass, but the server already runs `--reasoning off --reasoning-budget 0`, so no request mechanism was tested on its own |
| `/apply-template` + `/tokenize` against `usage` | Exact match, with and without tools (one prompt each) |
| Oversized prompt | HTTP 400, `exceed_context_size_error` |
| Prefix cache | 370 of 381 prompt tokens reused on the second request |
| Changing the tool set | Keeps the system prompt cached, loses what follows |

Deviations from SPECS: the context is 16384, not 4096, and the model has no
alias, so its id is a file path. SPECS allows both to be configured, and no
server change is needed.

### Disabling reasoning is backend-specific (2026-11-25)

Observed on LM Studio with qwen3-8b, which is **not** the reference backend:

- `chat_template_kwargs.enable_thinking=false` and `reasoning_budget_tokens=0`
  were ignored without any error; `reasoning_effort="none"` worked.
- Unknown endpoints (`/props`, `/apply-template`) answered 200 with a body that
  is not the expected one.

Consequence for M1: select the mechanism in configuration, verify it by
observing a real reply, and never treat HTTP 200 as proof of a capability.

## Known limitations

- No figure from LM Studio or Windows counts towards a GOALS target.
- The Firebat runs PicoClaw against the same single-slot backend. It was left
  running, so measurements may include contention.
- `tool-*-revisar` and `tool-*-review` require a tool call, but GOALS also accepts
  a clarification. The scorer cannot yet recognise one, so it under-reports there.
- The direct baseline runs only the `chat` and `llm_tool` cases.
- PicoClaw baselines (current and minimal) have not been run.
- A cold KV cache after a server restart has not been measured.
- TTFT is not measured, because there is no streaming.
- `-race` cannot run on the development PC (no C compiler).

## M1, M2 and Telegram evidence (2026-11-25)

- Delivery order changed at the owner's request: Telegram was brought forward.
- The service runs on the Firebat as an unprivileged account. A real Telegram
  message was answered through the direct route (0 ms, no model call) and another
  through the model. That chat reply took 3.6 s while a benchmark was competing
  for the same slot, so it is an observation and not a measurement.
- Native `read_file` and `list_dir` pass traversal, symlink, FIFO, size and
  cancellation tests as an unprivileged user on the Firebat's Linux.
- Unit tests pass on Windows and Linux. The race detector has not been run.

Not yet shown: file tools with the real model, the tool round trip over
Telegram, and everything in Proxmox.

The `no_cache` benchmark regime overlapped with live Telegram use and a test run,
so it must be repeated before its figures are used.

### Direct llama.cpp baseline (2026-11-25)

Raw data: [warm_prefix](../benchmarks/results/m0-direct-warm_prefix.json),
[no_cache](../benchmarks/results/m0-direct-no_cache.json). Ten repetitions of 20
cases per regime, client on the same host, no errors or timeouts.

| Regime | Workload | n | p50 | p95 | Correct | Median first prompt |
|---|---|---|---|---|---|---|
| warm_prefix | chat | 80 | 0.68 s | 2.55 s | 80/80 | 70 tokens |
| warm_prefix | single tool | 120 | 3.49 s | 5.49 s | 100/120 | 290 tokens |
| no_cache (contaminated) | chat | 80 | 1.12 s | 3.05 s | 80/80 | 70 tokens |
| no_cache (contaminated) | single tool | 120 | 6.55 s | 9.21 s | 99/120 | 290 tokens |

Generation ran at 20.4 tokens/s. These are backend figures, not NanoAgent's, and
the prompts are much shorter than the 600 and 1000 token ceilings in GOALS, so
they do not show those targets as met. They do make them look reachable, which
eases the latency concern raised in the plan.

All 20 warm failures are `tool-es-revisar` and `tool-en-review`, where
the model never called the tool (see Known limitations). Repeated prompts give
warm_prefix close to its best possible cache use.

## Tool settings over chat (2026-11-26)

At the owner's request, tool settings and secrets (Proxmox first) are entered in
Telegram with `/set key value` rather than through environment variables.

- Commands are handled by the channel before the agent: their text never reaches
  the model, the session history or the logs. Only keys declared by an enabled
  tool are accepted, each with its own validation.
- The bot deletes each `/set` message after processing it, even when the value
  is rejected. If the deletion fails, it says so.
- Values are stored in `/var/lib/nanoagent/store.enc` (AES-256-GCM, written
  atomically). The service account alone can read that directory. The key is
  `NANOAGENT_STORE_KEY` in `/etc/nanoagent/env`, readable by root only.
- Proxmox trust is either a pinned SHA-256 certificate fingerprint or a CA
  certificate. Plain unverified TLS cannot be configured.

Limits, accepted by the owner:

- The key lives on the same server, so encryption protects copies and backups of
  the state directory, not someone with root on the host.
- Bot chats are not end-to-end encrypted. A secret passes through Telegram's
  servers, and stays in the history of any device that received it before the
  bot deleted it.
- This departs from SPECS section 8 ("secrets via environment or protected
  credentials file") in how secrets arrive, though the encrypted file is a
  protected credentials file.

## Hybrid answers instead of phrase rules (2026-11-26)

At the owner's request, Proxmox phrase rules were removed: the model now reads
every request and chooses tool and filters. Only "what time is it" and the
mutation and path guards are still decided without the model.

- Tool data with a presenter (guests, nodes, storage, tasks) is rendered by
  code, exactly, after the model's comment. The model is told that the user
  already sees the data, so it writes one or two sentences, or nothing.
- History keeps the comment and a marker, never the data. A failed lookup is
  not kept, so the model does not repeat an old error instead of looking again.
- Tool groups stay at three per request: listings (guests, nodes, storage),
  tasks and backups (tasks, guests, generic read), detail (generic read, guests, nodes).
- `proxmox_get` reads any API path except `/access`. A 4B model writes wrong
  paths, so the common cases got dedicated tools. With the generic tool alone
  it invented "no failed backups" from a node listing.

Observed on the Firebat with the real cluster (single runs, not a benchmark):
listings 5 to 9 s, a free-form configuration summary 20 s. "Which machine should
I check first?" still gets a clarifying question instead of a lookup, as in
the M0 baseline.

This trades G04's zero-model path for language coverage, and adds roughly
3 to 9 s to listings that used to answer instantly.

## Shell commands over SSH with approval (2026-11-26)

At the owner's request, accepting the risk for a personal homelab, the agent
can run model-written shell commands on Proxmox hosts and VMs over SSH. This
goes beyond SPECS (no shell in the MVP, no mutations by default).

- `run_command(target, command)`. Targets come from `/set ssh.targets`. The
  Ed25519 key is generated on first use and kept in the encrypted store;
  `/sshkey` shows the public half.
- Host keys must be confirmed with `/trust NAME` after comparing the
  fingerprint the bot shows; a changed key is refused.
- Recognized queries (an allowlist of commands and read-only subcommands, and
  `pct exec ID --` with an allowed inner command) run directly. Anything else,
  including whatever the classifier cannot parse, returns `ErrNeedsApproval`.
  The bot then shows the exact command and machine with Run and Cancel buttons.
  An approval binds tool, arguments and caller, can be used once, and lapses
  after 5 minutes.
- The classifier is a convenience, not a sandbox: a read-only command can
  still reveal data, and SSH runs as whatever user each target specifies
  (often root). The phrase-based mutation guard no longer refuses when this
  tool is enabled, since changes now go through approval.
- Output is shown exactly (up to 3000 characters) with a short model comment.
  Commands time out after 45 s; the turn limit rose to 120 s on the Firebat.

Tested with a fake SSH server: host trust, refused keys, changed host keys,
timeouts and the approval flow. Not yet run against the real hosts.

### Local target and default tool group (2026-11-26)

- `run_command` has a built-in `local` target, which is also the default: the
  agent's own container, run as `nanoagent` inside the systemd sandbox
  (read-only system, no capabilities) through `/bin/sh -c`, in its own process
  group so that a timeout kills the whole tree. The same approval rule applies.
- Unprivileged ping needed `net.ipv4.ping_group_range` widened to include the
  service group (`/etc/sysctl.d/60-nanoagent-ping.conf` on the Firebat) rather
  than granting `CAP_NET_RAW`.
- A request that matches no keyword group now gets the general group (commands,
  guests, nodes), and the model decides whether to use it. Only plain small talk
  ("hola", "gracias") gets none. Before this, "haz un ping" received no tools and
  the model invented a permission refusal.

## Proxmox changes with a separate write token (2026-11-26)

- `proxmox_change(method, path, params)` sends any POST, PUT or DELETE to the
  Proxmox API with a second token (`proxmox.write_token_id` and
  `proxmox.write_token_secret`). It always asks for approval, showing the exact
  call; password-like values are partly hidden in the message, not in the call.
  Task UPIDs are followed until the task ends. `/access` paths are refused.
- The read-only client cannot send anything but GET.
- Honesty: asked "can you create an LXC?" without a write token, the model asked
  for details as if it could. Two fixes, because the prompt rule alone did not
  hold: the tool's description says UNAVAILABLE on every request while no write
  token is set, and calls fail with a first-person "I have no permission".
- `run_command` refuses commands with placeholders such as `<vmid>`.

## Process search, notes and follow-ups (2026-11-27)

- `find_process(program)` runs one fixed, read-only script on every SSH
  machine. On a Proxmox node the host sees the processes of all its LXCs,
  Docker inside them included; `/proc/<pid>/cgroup` names the container. No
  `pct exec`, so no approval. The program name is validated before it enters
  the script. A small model could not compose that loop itself.
- `agent.notes` (≤1500 chars) adds the operator's facts to the system prompt;
  the prompt changes only when the notes do, so the prefix cache holds.
- A short message that matches no keyword ("ok, do it") keeps the previous
  turn's tools. Tool names the model leaks are replaced by plain words.

## Releases, /update and rollback (2026-12-01)

- Updates install GitHub Releases, not a pull-and-build on the server: no Go
  or git there, no build next to the model, and the binary is the one CI
  tested. A release is published for each `v*` tag.
- Versions live in the state directory with a `current` link, so the service
  updates itself without root. Downloads are checked against `SHA256SUMS`
  and the new binary must accept the current config before the switch.
- Automatic rollback is a shell `ExecStartPre` script, independent of the
  binary it guards: three unconfirmed starts send `current` back. The agent
  confirms a version 20 s after its first successful poll.
- Buttons carry the exact version, so an old message cannot install anything
  other than what it showed. Details: `docs/updates.md`.

## One Proxmox token is enough (2026-12-03)

- Changes use `proxmox.write_token_*` when both are set, otherwise the main
  token. Proxmox decides what a token may do; a refusal (403) is reported as
  missing permission, with the role it needs. The model is told the change
  tool is unavailable only when no token is configured at all.
