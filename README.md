# lunarproxy

One compact daemon that fronts three pluggable backends — **zkAPI** (private
paid inference), **Tor** (system daemon), and **ShadeNet** (local shadenet
proxy) — behind a single **OpenAI-compatible API**. Clients point at one place;
lunarproxy wires and supervises the rest.

Written in Go, standard library only.

## What it does

- **OpenAI-compatible API** (`/v1/chat/completions`, `/v1/models`, streaming
  preserved) that reverse-proxies to the local `zkapi-clientd` daemon.
  Optional Bearer-key auth; JSON 502 when zkapi is down.
- **Transport-agnostic**: the same API serves `tor://`, `shadenet://` and
  direct routing — lunarproxy configures the zkapi profile accordingly.
- **One deposit flow for both networks**: `lunarproxy deposit` wraps each
  backend's own CLI, prints a uniform banner (network, address, minimum
  amount), streams the real output, forwards Ctrl-C (both flows are
  resumable), and never prints tokens.
- **Supervision**: starts/reuses the shadenet proxy and the zkapi daemon,
  restarts crashed children (up to 8×), and shuts everything down on Ctrl-C —
  at any phase (startup included), with a group SIGKILL sweep so no child or
  helper survives. A second Ctrl-C force-quits immediately.

## Install / build

```
cd lunarproxy
go build -o lunarproxy .
```

## Quick start

```
lunarproxy config \
  --transport shadenet \
  --shadenet-addr 127.0.0.1:8118 \
  --shadenet-token @shade-tree-node/.shadenet/proxy-token \
  --shadenet-dir  shade-tree-node/.shadenet \
  --shadenet-bin  shade-tree-node/target/release/shadenet \
  --zkapi-bin     zkapi-clientd/zkapi-clientd \
  --zkapi-config-dir ~/.config/zkapi \
  --api-key my-secret
lunarproxy deposit all     # stake ShadeNet + fund zkAPI (Ctrl-C pauses, resumable)
lunarproxy start           # serves http://127.0.0.1:8790/v1
```

Then any OpenAI client works:

```
curl -s http://127.0.0.1:8790/v1/chat/completions \
  -H 'Authorization: Bearer my-secret' \
  -H 'Content-Type: application/json' \
  -d '{"model":"openai/gpt-oss-20b","messages":[{"role":"user","content":"hi"}]}'
```

## Commands

| Command | Purpose |
| --- | --- |
| `config` | Save settings (flags below). `none` clears most values. |
| `status` | Show redacted config + component reachability. |
| `deposit [zkapi\|shadenet\|all]` | Run the funding/stake flow for the chosen backend, including the zkapi interactive setup when the profile needs it. |
| `start` | Configure + launch the stack and serve the API. Ctrl-C stops all. Runs the zkapi interactive setup itself when needed (TTY) — otherwise points at `deposit zkapi`. |
| `version`, `help` | As expected. |

### First-time setup

`lunarproxy start` with no config (or with missing/invalid fields) offers an
interactive wizard:

```
There is no active configuration. Would you like to configure now? [Y/n]
Would you like to use Tor [T], Shadenet [S], or no network privacy [N]?
Use zkapi? [M]ainnet, [T]estnet, or [N]one (direct API endpoint)?
Would you like to use a prompt rewriter? [y/N]
```

Each answer is validated; secrets are read without echo. The wizard saves a
0600 config and continues startup. In a non-interactive shell it prints what
is missing instead of hanging.

### Config flags

`--zkapi-mode mainnet|testnet|none` selects the zkapi network or a direct
OpenAI-compatible endpoint. Direct mode uses `--direct-api-url URL` (a
trailing `/v1` is accepted) and optional `--direct-api-key` (otherwise the
client's `Authorization` header is passed through). Direct endpoints may use
the selected transport; ShadeNet requires HTTPS because its proxy is
CONNECT-only.

`--transport tor|shadenet|direct` · `--tor-addr` (default 127.0.0.1:9050) ·
`--shadenet-addr` (default 127.0.0.1:8118) · `--shadenet-token` (`@file` reads
it from a file; `none` clears) · `--shadenet-token-file` · `--shadenet-dir`
(state dir with `config.toml`/`identity.json`; needed for `start` to spawn the
proxy and for `deposit` to `init` a fresh identity) · `--shadenet-bin` ·
`--zkapi-bin` · `--zkapi-config-dir` · `--zkapi-port` (default 8791) ·
`--rewriter-url` / `--rewriter-model` (local rewriter LLM) ·
`--agent-guard strict|off` · `--rewriter-api-key` · `--rewriter-notice reasoning|metadata|off` ·
`--rewriter-instruction-file` · `--rewriter-strategy simple|chain|semantic|chain-style-a|chain-style-b|chain-double` ·
`--api-key`
(optional Bearer key for lunarproxy's API; `none` clears) ·
`--testnet-password` (the zkapi sepolia shared testnet password, set once;
`@file` reads it from a file, `none` clears — it is passed to the daemon as
`OA_ZKAPI_TESTNET_PASSWORD`, which overrides everything, so `start` and
`deposit zkapi` never prompt for it) · `--env-file`
(optional `KEY=VALUE` file sourced into child daemons — secrets stay out of
config.json).

Binaries are located by config path first, then `PATH`; there is no automatic
search of the surrounding directories. Install the daemons however you like —
record their locations with `--zkapi-bin` / `--shadenet-bin` (or rely on
PATH). The zkapi profile and shadenet state dirs are likewise whatever you
save with `--zkapi-config-dir` / `--shadenet-dir`; unset `shadenet-dir`
falls back to the shadenet CLI's own default (`~/.config/shadenet`).

Config lives at `~/.config/lunarproxy/config.json` (mode 0600; directory
0700), override with `LUNARPROXY_CONFIG`.

## Deposit flow details

- **zkAPI**: runs `zkapi-clientd --config-dir DIR serve`. When the profile has
  never been set up, the daemon exits asking for `config --setup` —
  lunarproxy then runs that interactive flow itself (password prompts and
  questions are forwarded verbatim; from a non-TTY context it instead points
  you at `lunarproxy deposit zkapi`) and resumes. If `--testnet-password` is
  configured, the daemon receives it via the environment and the setup prompt
  is skipped entirely. While the private balance
  is short it prints lunarproxy's banner with the network (as zkAPI words it,
  e.g. *Ethereum Sepolia (test network)*), the funding address and the
  minimum spending balance. Ctrl-C forwards to the daemon, which preserves
  its recovery records; rerun to resume. When `Ready for inference.`
  appears, the deposit is done.
- **ShadeNet**: with no identity in `--shadenet-dir`, runs `shadenet init`
  (interactive, forwarded verbatim); then `shadenet register-member`, printing
  the stake amount, address and chain label (*Sepolia*, *Ethereum mainnet*,
  *Holesky*). Ctrl-C pauses; rerun resumes. `member is already staked` is a
  clean success.
- Mainnet vs sepolia is always the backend's own wording — lunarproxy never
  guesses the network.

## Privacy notes

- `--transport tor` requires your **system Tor** daemon (lunarproxy does not
  manage it). `--transport shadenet` uses the local shadenet CONNECT proxy;
  if it is not running, lunarproxy spawns it from `--shadenet-dir`.
- lunarproxy only adds an auth hop locally; it never downgrades a transport.
  zkAPI's rule stands: cover traffic and MCP delegation remain Tor-only.
- The shadenet token is stored 0600 and redacted in `status`.

## Backing up credentials and funds

There is no single *file*, but you can converge on a single *directory*.
Secrets live in exactly three places:

1. **lunarproxy's own config** (`~/.config/lunarproxy/config.json`): the
   OpenAI-endpoint API key and the shadenet proxy token (keep it inline,
   not `@file`/`token_file`, or back those files up too).
2. **The zkapi profile** (`--zkapi-config-dir`): everything zkAPI — the
   local signing key, note state, `funding/` deposit/recovery records and
   the per-deployment wallet directories. The daemon itself says it:
   *"The signing key stays in your private zkAPI client config directory;
   back up that directory."*
3. **The shadenet state dir** (`--shadenet-dir`): `identity.json`
   (membership identity), `funding.key` (the wallet key that controls your
   staked bond — lose it and the stake is unrecoverable) and `proxy-token`
   (the CONNECT credential).

Point both backends inside lunarproxy's config dir and one backup covers
everything:

```
lunarproxy config --zkapi-config-dir ~/.config/lunarproxy/zkapi \
                  --shadenet-dir      ~/.config/lunarproxy/shadenet
```

Regenerable and safe to skip: `daemon.lock`, `management-token` (recreated
on serve), and embedded Arti's state/cache (`~/.local/state/shadenet/arti`,
`~/.cache/shadenet/arti` — Tor directory/guard state only, no secrets).

## API surface

- `POST/GET /v1/*` → proxied to zkapi-clientd (OpenAI-compatible; SSE
  streaming preserved via unbuffered flushing).
- `GET /v1/models` → served stale-while-revalidate from a cache warmed at
  startup (the daemon's own list fetch runs through the transport tunnel and
  can take tens of seconds). The last good list is persisted next to the
  config (`models-cache.json`), so even a fresh restart serves it at once
  while the daemon warms up; a stale list is served rather than failing
  during daemon restarts; the cache refreshes in the background every 10
  minutes; a cold miss passes the daemon's own non-200 status and body
  through verbatim.
- `GET /healthz` → `{"lunarproxy":"ok","zkapi":"reachable|down","transport":{...}}`.
- Optional `Authorization: Bearer <api_key>` on `/v1/*` when configured.

## Optional agent guard

Run `lunarproxy config --agent-guard strict` and restart lunarproxy to enable
this local check. The saved setting is `"agent_guard": true`. Check with
`lunarproxy status`. Use `--agent-guard off` and restart to restore the
default behavior.

The guard scans every decoded JSON string (including keys) in each
`POST /v1/*` before the prompt preview or rewriter, and checks the entire
rewritten request again before forwarding. This covers earlier turns,
assistant tool calls and nested tool results in the submitted history, even
with `X-Lunarproxy-No-Rewrite: 1`. The guard never edits tool output. For
example, a stack trace containing `/Users/example/project/app.py` blocks
the entire request. Use project-relative paths in your tools and remove
the offending entry from history before retrying.

- A likely home path (`/Users/name`, `/home/name`, `C:\Users\name`) or common
  ASCII email address returns HTTP 403 with error type `lunarproxy_agent_guard`.
  A legitimate example or sandbox home can match too. This includes paths
  in system messages that the rewriter would otherwise have discarded.
- Use UTF-8 JSON object bodies of at most 8 MiB. Invalid or unreadable
  bodies (400), oversized bodies (413), Content-Encoding headers and
  non-POST request bodies (415) are rejected. Guard errors omit matched text.
  Local request stage lines report byte counts and rewrite previews are
  suppressed. Client-facing rewrite notices follow the normal settings.
- This is a best-effort check for accidental disclosure. It does not inspect
  headers, URLs, encoded file contents or model responses. It cannot detect
  every identifier, obfuscated or split values, or infer identity from
  combinations of facts. No history is accumulated by the guard.

## Request stage logging

By default, every `POST /v1/*` prints its main stages to stdout, even in default
(non-verbose) mode:

```
Request received: "Tell me about dogs .... [184 chars]". Sending to remote model
Still waiting... 30s
Received response: [342 chars]
```

- The preview is the last user message (or a completions `prompt`),
  whitespace-normalized. `[N chars]` appears only when the text is
  truncated; a request that fits is shown in full without a length. A
  tool-continuation request ends with a tool result, so it is shown as
  `[tool result] …` rather than replaying the previous user prompt. Bodies
  over 8 MB are proxied unreported rather than buffered.
- `Received response: [N chars]` is a live counter of response text received
  from the target model — answer content, target reasoning, and tool-call
  names/arguments; on a terminal it updates in place as the response grows
  (redirected output prints the first and final values). The daemon's local
  rewrite prelude is not a response — it arrives before lease acquisition
  and target inference — so it neither starts the counter nor stops
  `Still waiting...`. Each response write is forwarded to the client before
  the counter parses it, so reporting never buffers the stream.
- `Still waiting...` ticks every 30s until the real response starts; for
  streaming requests that is the first answer content, for JSON the
  completed body.
- With a rewriter configured, **lunarproxy rewrites the request itself**
  before it reaches the daemon, and the daemon is always started with
  `--clear-rewriter` so it cannot rewrite a second time. The transcript lives
  in lunarproxy, so a daemon restart does not re-normalize history. The
  rewrite stage is reported as `Rewrote: "Provide information about dogs
  ... [214 chars]". Sending to remote model`; the first line reads
  `... Sending to rewrite`. The visible prelude label is
  `lunarproxy prompt rewrite`.
- `--rewriter-strategy` selects the normalization strategy. `simple` is the
  original one-query control. `chain` (the default) detects the language,
  translates through Chinese (or English for Chinese sources), and translates
  back. `chain-style-a` and `chain-style-b` apply explicit neutral-style rules
  on both legs. `chain-double` adds a second independent pivot. `semantic`
  extracts a language-independent meaning form and regenerates from it. The
  benchmark harness in `scripts/` and the opt-in Go tests compare these
  strategies with a no-rewrite control and pseudonym-to-blob attribution.
  `fetch_topic_disjoint_modern.py` builds a modern corpus whose reference
  blobs never share a story/question with the test quotes, and
  `explain_tells.py` asks the attacker to justify correct matches and
  clusters the recurring cues.
- Before the rewritten request leaves lunarproxy, every system/developer
  message is replaced by one fixed canonical harness prompt. The pi profile
  is the static pi 1.0.0 default (tool instructions and rules, without docs
  paths, cwd, skills, project context, or model identity); Claude Code, Codex
  CLI, Gemini CLI, and opencode have concise canonical profiles. Unknown or
  custom prompts fall back to a generic minimal assistant prompt. User,
  assistant, and tool messages are not rewritten by this step.
- The transcript and an in-memory response cache live in lunarproxy. A
  transcript cache hit (no rewriter HTTP call) is logged as
  `Rewrote (cached): …`, so `Sending to rewrite` is never followed by
  silence. A lunarproxy restart starts a fresh transcript and cache; the
  first request may then re-normalize earlier turns, while subsequent daemon
  restarts leave the transcript untouched.
- The rewriter forwarder resolves the configured URL to its
  chat-completions endpoint with the same rules the daemon used (a URL with
  no path gains `/v1`, a full `/chat/completions` URL is used as-is), calls
  it directly — no environment proxies, no redirects, same timeouts — and
  forwards the response with framing and hop-by-hop headers stripped. The
  `Rewrote:` preview unwraps the rewriter's `{"texts":[…]}` response
  contract. Rewrite-call failures are reported (`Rewrite call failed: …`)
  and the error passed through.
- Models reads are reported too (`Models request: served from cache (age …)`
  or a cold fetch), so a client retry that turns out to be a model-list
  fetch is visible.

## SSE keep-alive

Clients with body timeouts (undici's `bodyTimeout` and kin) kill a stream
that goes silent while the daemon prepares access or the model thinks — the
access-preparation phase can take minutes with no bytes flowing after the
rewrite notice. So whenever a streaming response goes quiet for 15 seconds,
lunarproxy injects an SSE comment line (`: keep-alive`) — invisible to every
SSE parser — which resets the client's silence timer. Injection never counts
as `Received response` (that starts at the target's first real answer
content), and non-streaming JSON responses are never touched. The watchdog
is stopped and joined from a defer: when a client disconnect makes the
reverse proxy abort the response copy (`http.ErrAbortHandler`), the
keep-alive can never be left writing to a torn-down `ResponseWriter`.

## Process supervision and recovery

lunarproxy treats its children as a supervised tree, not fire-and-forget
processes:

- Each managed child (shadenet, zkapi-clientd) runs in its own process group
  and records an identity-checked pidfile under `~/.config/lunarproxy/run`.
  A second lunarproxy for the same listen address is refused by an instance
  lock, so two supervisors cannot fight over the same children.
- On Linux, children get a parent-death signal, so a lunarproxy panic or
  SIGKILL still takes them down. On the next start, stale pidfiles are
  checked against host, executable and `/proc` start time before a surviving
  child is terminated; an unrelated process is never signaled. Orphans from
  versions that predate pidfiles are also reaped by matching the expected
  executable and full command line (and, for walletd, its `--listen`
  address), so an upgrade cannot be blocked by an old daemon or companion.
- A child exit is detected directly (not by polling a port). Its whole
  process group is swept, so a daemon's orphaned wallet companion cannot
  linger, and the child restarts with capped exponential backoff (1s → 30s).
  The restart budget resets after five healthy minutes.
- The API listener stays up while a child restarts. Requests that arrive
  during that window get lunarproxy's own 502 and an explicit
  `No response: the zkapi daemon is unavailable` line; they are never
  counted as model responses.
- The daemon applies the same parent-death/pidfile discipline to
  `zkapi-walletd`. Its startup funding checks retry transient RPC/companion
  failures with backoff instead of exiting, and an interrupted lease left by
  a killed process is recovered through the companion's journaled
  `/wallet/settle` proof. Recovery never issues a new lease, signs a new
  request, or spends; non-idempotent lease issuance is never blindly
  retried.
- Lease-issuing routes are gated until funding/recovery completes. The
  daemon reports its gate on `/healthz` (`X-ZKAPI-Ready`), and lunarproxy
  waits for it before printing `daemon ready` or starting the public API, so
  client retries cannot race recovery and time out behind it. During the
  gate, direct daemon callers get a fast 503 with `Retry-After`.
