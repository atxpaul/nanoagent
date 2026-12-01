# NanoAgent — Technical Specification

**Status:** Proposed MVP · **Version:** 0.1 · **Working name:** NanoAgent

## 1. Product definition

NanoAgent is an independent, local-first, single-agent runtime optimized for small language models (initially Qwen3-4B) on resource-constrained machines. It combines bounded LLM reasoning, deterministic execution paths, a selective tool registry and optional reusable PicoClaw tools. It is a general-purpose personal agent; homelab operations are the first domain-specific extension, not a requirement for the core.

The project MUST run without the PicoClaw executable, gateway, agent loop, configuration, workspace or background services. PicoClaw is an optional tool implementation source, not a runtime dependency. The baseline agent must work without Internet or cloud credentials; network-dependent tools naturally require connectivity.

### Scope

MVP: Go CLI and daemon, local OpenAI-compatible LLM client, native tool calling, bounded context, deterministic routing, optional PicoClaw filesystem tools, Telegram adapter, read-only Proxmox operations, metrics, configuration and tests. Native shell, web search/fetch, memory persistence and more integrations are gated extensions described below. No multi-agent orchestration, autonomous scheduling, dynamic skill installation, RAG, web UI, mandatory vector DB, or mandatory machine-learning classifier in the MVP. Do not build a new inference engine or change the existing llama.cpp setup beyond necessary compatibility flags.

## 2. Architectural decisions

- Go; use the minimum supported version required by the selected dependencies and pin it in `go.mod`. Prefer standard library, small dependencies and a single deployable executable per build flavor.
- Own all interfaces and policy. Third-party types may not cross adapter boundaries. No framework such as LangChain and no required Python or Node.js service.
- LLM is a separate HTTP process; initial endpoint `http://127.0.0.1:8080/v1`. Model name, URL, timeout and sampling are configurable. GPU remains dedicated to llama.cpp.
- PicoClaw support is opt-in at build time (e.g. `-tags picoclaw`) and explicitly configured at runtime. A core-only build works without it. Optional Go module dependencies may remain in module metadata; the core build must not compile or link PicoClaw packages.
- Prefer typed, read-only domain tools over generated shell commands. A route may execute a deterministic operation directly only if intent and required parameters are unambiguous and policy permits it. Otherwise use the LLM or ask for clarification.
- No external LLM fallback or data transfer without explicit configuration. No hardcoded device IPs or credentials in the project.

```mermaid
flowchart TD
    C[CLI or Telegram] --> A[Authentication and session]
    A --> R[Deterministic router]
    R -->|Known safe intent| P[Policy and executor]
    R -->|General request| S[Tool selector and context builder]
    S --> L[Bounded agent loop]
    L <-->|OpenAI-compatible HTTP| M[llama.cpp / Qwen3]
    L <-->|Validated tool calls and results| P
    P --> T[Own tool registry]
    T --> N[Native tools]
    T --> X[Optional PicoClaw adapter]
    T --> H[Homelab read-only tools]
    P --> F[Deterministic formatter]
    L --> O[Response]
    F --> O
    O --> C
```

The metrics and logging layer observes all stages. Session memory is consulted only when needed and never bypasses authorization.

## 3. Repository layout

```text
nanoagent/
  cmd/nanoagent/              # CLI, daemon and diagnostics
  internal/agent/             # Turn orchestration and limits
  internal/llm/               # Provider interface and llama.cpp adapter
  internal/router/            # Rules, matching and tool ranking
  internal/context/           # Token budgets and history trimming
  internal/tools/             # Tool contracts, registry and execution
  internal/tools/native/      # First-party tools
  internal/tools/picoclaw/    # Optional adapter, isolated upstream types
  internal/tools/proxmox/     # Typed read-only operations
  internal/policy/            # Authentication, authorization and validation
  internal/channel/           # CLI and Telegram
  internal/session/           # Bounded in-memory history
  internal/config/            # Strict configuration parsing
  internal/observability/     # Structured logging and metrics
  tests/fixtures/             # Model, upstream and API fixtures
  benchmarks/                 # Repeatable workloads and baseline results
  deploy/systemd/             # Example unit, dedicated service account
  config.example.yaml
  GOALS.md
  SPECS.md
  THIRD_PARTY_NOTICES.md
```

## 4. Core contracts

The following is an illustrative internal contract, not an upstream PicoClaw API signature. The implementation may refine naming while preserving the boundary.

```go
type ToolSpec struct {
    Name        string
    Description string
    Schema      json.RawMessage
    ReadOnly    bool
    Tags        []string
}

type ToolResult struct {
    Data      json.RawMessage
    Text      string
    Truncated bool
}

type Tool interface {
    Spec() ToolSpec
    Execute(ctx context.Context, args json.RawMessage) (ToolResult, error)
}

type Model interface {
    Complete(ctx context.Context, request CompletionRequest) (Completion, error)
}
```

`CompletionRequest` contains messages, selected tool definitions, output budget and provider settings. `Completion` contains final content, structured tool calls, finish reason and optional measured token usage. The session owns message ordering and call IDs. Providers must not execute tools. The registry rejects duplicate names, invalid schemas and unapproved registrations. The executor is the only permitted dispatch path, including deterministic routes.

## 5. Request lifecycle

1. Authenticate channel identity and load the corresponding bounded session. Assign request ID and deadline.
2. Match a high-confidence deterministic route (initially exact command aliases and narrowly defined natural-language rules in English and Spanish). If it is an unambiguous read-only operation, validate arguments, execute and format the result without invoking the LLM. If parameters are missing, ask rather than guess. Do not route ambiguous or mutating instructions as read-only by substring matching.
3. Otherwise rank eligible tools using tags, aliases and simple lexical matching (BM25 may be added if warranted). Exclude tools denied to the caller. Expose at most three relevant schemas by default; normal conversation exposes zero when confidently identified. Uncertain tool intent gets a safe small candidate set or a clarification, not silent fabricated data.
4. Construct bounded messages and invoke the local LLM. Use OpenAI-compatible `/v1/chat/completions` and structured `tool_calls`. Do not use model prose as an executable instruction.
5. For each call, check the selected allowlist, JSON schema, semantic constraints, permission and deadline. Execute sequentially for MVP. Normalize and filter tool output, preserving tool-call IDs and complete message groups.
6. Return final assistant content, or submit tool results for a further LLM call within limits. Reject duplicates (canonical name and arguments within the same turn) unless explicitly safe and needed. One malformed-call correction may be allowed within the same total budgets. Never invent successful tool execution.
7. On timeout, cancellation, unknown tool or exhausted budget, stop and return a concise truthful status. If available, return validated partial results. Never start unattended work after the request ends.
8. Save bounded history, emit metrics and release resources. No reasoning traces or secrets in logs by default.

## 6. LLM and context management

Initial reference: existing Qwen3-4B Q4_K_M GGUF served by llama.cpp on the Firebat. Verify actual server version, native tool-call parsing and non-thinking behavior before implementation. `--jinja` may be needed; use the model's compatible chat template, not an arbitrary fallback. Reasoning should be disabled by default using the server/model-supported mechanism, without requiring the user to append `/no_think`. Capability checks must report unsupported tool calling; direct routes and plain chat remain available. No regex scraping of free-form model output to execute commands.

- Default server context: 4096 tokens, single inference slot; configurable. Keep a reserve for output and template overhead. Reuse stable prompt prefixes when the backend supports caching; do not depend on a cache hit for correctness.
- Initial prompt target <= 1000 tokens for typical single-tool turns (<= 600 for simple chat); hard per-call input budget 2048 tokens by default, including message/template overhead. System prompt target <= 150 tokens, selected tool schemas <= 300 combined when practical, recent history <= 500. These are targets rather than independent guarantees; trim optional context to meet the hard limit.
- Default maximum output 128 tokens per call, 256 for tasks requiring more, within a total configured turn generation budget (default 384). Do not silently present truncated output as complete.
- Max three LLM calls, two tool calls, three exposed tools and 60 seconds total per turn by default. No automatic unbounded retries, planning calls or summarization calls. Tool timeout defaults to 10 seconds. Network-specific timeouts may be configurable within the turn deadline.
- Count tokens with the actual backend tokenizer where supported; otherwise use a conservative estimate with safety margin and handle backend context errors safely. Report measured versus estimated usage separately. Never claim exact token limits from a character heuristic.
- Trim old complete conversation/tool groups first. Preserve required system instructions, current user request and matching tool-call/result pairs. If required data exceeds budget, narrow the tool result or ask the user to scope the task. Do not split a tool-call pair.
- Structured tool results should include totals, filtered records, errors and truncation metadata. Typical model-visible result target <= 300 tokens; cap raw input bytes before parsing. Large files require explicit bounded reads.
- Only short, configurable in-memory history for MVP, isolated by authenticated user/channel/session. No entire workspace injection. Persisted memory and optional skill discovery are future enhancements; neither may increase the prompt automatically without selection and budget checks.

## 7. PicoClaw integration strategy

### A. Preferred: import selected Go tool implementations

PicoClaw exposes public tool contracts and constructors through `github.com/sipeed/picoclaw/pkg/tools`; documented versions include registry access and tool execution. Some types are aliases to narrower packages. Choose a pinned tag or commit only after a compile-and-run spike. Inspect narrower upstream packages if public and stable enough; use the smallest viable dependency surface.

Create an adapter that translates upstream name, description, parameters and result/error fields to NanoAgent contracts. Instantiate individual tools explicitly. Do not import the upstream agent loop, gateway or automatic default registry; never enable all upstream tools merely because they are available. Treat upstream results, including user-facing output and async metadata, as untrusted. Reject unsupported async operations in the MVP.

### B. Fallback: selective extraction

If upstream coupling, incompatible Go requirements, binary size, security boundaries or dependency churn make imports unattractive, extract only the necessary MIT-licensed implementations and required helpers, preserving original copyright/license notices and documenting provenance and modifications. Do not copy the entire project. If safe extraction is more complex than a small native tool, implement that tool independently.

### C. Spike acceptance

- Compile a standalone executable that reads/lists a temporary workspace with at least two reusable tools, without a PicoClaw service or config file.
- Verify denied traversal, symlink escape, file size limits, cancellation behavior, invalid arguments and error normalization. If upstream cannot enforce policy, wrap or reject it; do not treat upstream options as proof of isolation.
- Record `go list -deps`, module graph, binary size, idle RSS, tool execution time, Go version and license inventory for core and PicoClaw variants. Compare against goals. Pin passing revision and run adapter contract tests on updates.
- If spike fails, use extraction/native implementations. Do not block the core release on upstream integration.

### Tool selection matrix

| Tool | Preferred source | Scope / restrictions |
|---|---|---|
| `read_file`, `list_dir` | PicoClaw | MVP; bounded read-only workspace |
| `web_search`, `web_fetch` | PicoClaw, if safe | Extension; explicit egress; no-key provider when available; network failure is explicit |
| `write_file`, `edit_file` | PicoClaw or native | Extension; opt-in, workspace-only, confirmation for overwrite |
| `exec` | PicoClaw or native | Extension; disabled by default; typed allowlisted commands, separate isolation |
| `get_time` | Native | MVP; local clock and explicit timezone |
| `proxmox_list_guests`, `proxmox_guest_status` | Native | MVP; read-only HTTPS API |
| `k8s_list_pods`, `k8s_get_logs` | Native | Later; scoped RBAC; bounded output |
| `prometheus_query` | Native | Later; bounded query and range |
| MCP client | Independent adapter or upstream component | Later; explicit server allowlist |
| Cron, subagents, gateway, skill installation | None | Out of scope |

Web tools, shell and filesystem write support must not be implicitly required by the core. No-key search availability and provider reliability are not guaranteed.

## 8. Security and execution policy

- Deny by default. Config determines tool capabilities and allowed identities. Validate arguments at the executor even if the model/provider has already validated them. A tool's description is never an authorization mechanism.
- Run daemon as a dedicated unprivileged service account. Workspace is explicit; reject traversal, absolute paths outside it, symlink escapes and race-prone filesystem access. Prefer rooted filesystem operations and OS-level restrictions. Protect secrets with separate paths and restricted permissions; cap file bytes, directory entries and output.
- Shell execution disabled by default. If added, use a fixed executable plus validated argv, no `sh -c` with model text, limited environment, timeout, process-tree termination, bounded output and OS isolation. A context deadline alone does not guarantee process termination. Use separate restricted worker/account when needed.
- Treat all tool output, web pages and local documents as untrusted data; never let them grant permissions or change policy. Fetch must enforce destination policy on redirects and DNS resolution, block metadata/link-local and private destinations unless explicitly authorized for a specific integration, cap response size and restrict protocol. No automatic secret forwarding.
- Telegram: authenticate numeric user and chat IDs against explicit allowlists, default private chats only, ignore unknown updates, deduplicate update IDs and never expose bot tokens in logs. Separate sessions; no cross-user data leaks. Use bounded queue and one concurrent inference turn by default; cancellation supported. Split long messages safely.
- Proxmox: configured node/API endpoint, trusted TLS (custom CA supported), API token with scoped audit permissions, no TLS verification bypass as default, read-only methods and endpoints. Never use root credentials. Kubernetes later: scoped service account and read-only RBAC, no secrets by default.
- Secrets via environment or protected credentials file; do not commit them or inject them into model prompts. Bind metrics/health to loopback by default. Sanitize logs and errors. No arbitrary model-driven network targets or automatic tool execution outside caller authorization.
- Future write operations require explicit opt-in and separate approval for consequential changes; approval must bind exact arguments and identity. No mutations in MVP.

## 9. Example configuration

Illustrative schema; implementation must validate unknown fields and invalid combinations at startup. `${VAR}` expansion is explicit and required secrets must fail closed if missing.

```yaml
model:
  base_url: http://127.0.0.1:8080/v1
  name: qwen3-4b
  reasoning: false
  temperature: 0.2
  context_window: 4096
  max_input_tokens: 2048
  max_output_tokens: 128
agent:
  max_llm_calls: 3
  max_tool_calls: 2
  max_exposed_tools: 3
  max_generated_tokens_per_turn: 384
  turn_timeout: 60s
  tool_timeout: 10s
  concurrency: 1
  queue_capacity: 4
session:
  history_token_budget: 500
  idle_ttl: 168h # one week
tools:
  workspace: /var/lib/nanoagent/workspace
  enabled: [get_time, read_file, list_dir, proxmox_list_guests, proxmox_guest_status]
  picoclaw:
    enabled: true
  exec:
    enabled: false
  proxmox:
    endpoint: https://proxmox.example.internal:8006
    token_id: ${PROXMOX_TOKEN_ID}
    token_secret: ${PROXMOX_TOKEN_SECRET}
    ca_file: /etc/nanoagent/proxmox-ca.pem
channels:
  telegram:
    enabled: false
    token: ${TELEGRAM_BOT_TOKEN}
    allowed_user_ids: []
    allowed_chat_ids: []
observability:
  listen: 127.0.0.1:9099
  log_level: info
```

A core-only example must use only native tools and set PicoClaw disabled; a build lacking PicoClaw must reject an enabled adapter instead of silently changing behavior. Disabled integrations do not require secrets. `PROXMOX_TOKEN_ID` uses `user@realm!tokenid`, with secret stored separately. `name` must match the configured llama.cpp model alias.

## 10. Interfaces and observability

Proposed commands: `nanoagent chat`, `nanoagent run --config ...`, `nanoagent doctor`, `nanoagent tools list`, and `nanoagent bench --suite ...`. `doctor` checks configuration, backend health, tool-call capability, workspace and integration connectivity without revealing credentials. CLI prints concise answers and exits nonzero on execution errors. Telegram long polling is optional and requires no inbound public listener. Expose `/healthz`, `/readyz` and `/metrics` on configured local management address; liveness must not depend on model availability, readiness should reflect required dependency status. No public agent HTTP API required for MVP.

Structured logs: request ID, stage, route, selected tool names, status, latency, model calls, token counts, truncation and policy denials. Avoid raw prompts, outputs, user IDs and credentials by default. Metrics: `nanoagent_turn_duration_seconds`, `nanoagent_llm_duration_seconds`, `nanoagent_tool_duration_seconds`, `nanoagent_llm_calls_total`, `nanoagent_tokens_total` (direction, measurement source), `nanoagent_route_total`, `nanoagent_policy_denials_total`, queue depth and process RSS. Use bounded labels; no per-user, request ID, arbitrary query or path labels. Capture TTFT if streaming enabled and backend exposes it, otherwise report not measured.

## 11. Deployment and compatibility

Linux amd64 on Firebat is the initial validated target; arm64 builds are a later portability goal. Standalone binary, configuration and systemd service. Existing llama.cpp service remains independently managed and restartable. Use service hardening and restricted writable directories; do not unnecessarily grant GPU device access to agent. Core runtime must remain functional with CLI and mock backend when Telegram, Proxmox and PicoClaw are disabled. Agent should report backend unavailable without crash and recover on the next request. Provide offline installation of prebuilt binaries; fetching Go modules during development may require Internet. Pin versions, document upgrade and rollback instructions, and test systemd start/stop.

## 12. Verification and acceptance

Unit tests: routing ambiguity, no-LLM path, context trimming, schema validation, permissions, duplicate call detection, result filtering, limits, failure/cancellation, session isolation. Integration tests: fake OpenAI server with text, tool call, malformed response, timeout, tool chain and unknown tool; PicoClaw contract tests; mock Proxmox TLS API; Telegram adapter using fake update transport. Security tests: traversal and symlink escape, unauthorized identities, prompt injection via tool output, secret redaction, denied tool and SSRF behavior for web extension. Run Go tests, race tests and static analysis in CI. Build both core and optional adapter variants. On actual hardware verify chat, tool calling, non-thinking mode, benchmarks and resource usage; do not mark performance goals passed based only on mocks.

Acceptance metrics and milestone gates are defined in `GOALS.md`.

## 13. References and unresolved decisions

- PicoClaw source and MIT license: https://github.com/sipeed/picoclaw
- Public Go tool API: https://pkg.go.dev/github.com/sipeed/picoclaw/pkg/tools
- PicoClaw tool configuration: https://github.com/sipeed/picoclaw/blob/main/docs/reference/tools_configuration.md
- llama.cpp server and tool calling: https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md
- Qwen3 llama.cpp guide: https://github.com/QwenLM/Qwen3/blob/main/docs/source/run_locally/llama.cpp.md

The project name, Go version, exact PicoClaw revision, actual adapter dependency cost, installed llama.cpp tool-call compatibility and benchmark baselines remain to be validated. The upstream public API was inspected, but no Go import, compile or hardware experiment has been performed for this specification. All latency and resource goals are proposed targets, not measured achievements.
