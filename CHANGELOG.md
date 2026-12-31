# Changelog

All notable changes to this project will be documented here.

## [Unreleased]

## [0.18.6] - 2026-12-31

### Fixed

- Reject mismatched parameter closing tags at the parser source (including tag repair and checked batch paths) so adjacent arguments are never swallowed.
- Close `ambiguousACPBoundary` leaks in both stream and non-stream finalization and `decodeToolFrame`.
- Harden bridge metadata normalization for complete uppercase/lowercase forms and duplicate closing wrappers accompanied by recognized metadata while rejecting unsafe/unclosed suffixes.
- Unify trailing self-corrected batch normalization with strict code-span masking, unclosed-parameter checks, metadata normalization, and `acp_repair_parameter_tags` gating.
- Eliminate redundant reference-frame decoding on confirmation and replan paths and stop stalled confirmations/non-replan repair loops at the immediate budget.

## [0.18.5] - 2026-12-31

### Fixed

- Recover valid trailing ACP tool batches after malformed self-correction and keep bounded repair fail-closed without leaking protocol XML to clients.

## [0.18.4] - 2026-12-30

### Fixed

- Prevent valid Claude Code ACP XML tool calls followed by bridge metadata from leaking into assistant text or stopping the task; normalize only the recognized metadata suffix and fail safely on malformed protocol.

## [0.18.3] - 2026-12-30

### Fixed

- Bound repeated malformed ACP tool repair and inspection-replan loops so Helium failures terminate promptly instead of consuming the recovery deadline and accumulating large hidden prompts.

## [0.18.2] - 2026-12-29

### Fixed

- Keep the source plugin metadata and Makefile default aligned with v0.18.2 release artifacts.

## [0.18.1] - 2026-12-29

### Added

- `tool_call_repair_max_extended` (0-10, default `1`): positive values bound extended ACP tool-call repair and inspection replanning rounds; explicit `0` makes an unchanged failure stop after the immediate repair budget instead of waiting for the recovery deadline.
- Replanning read-only tool matching is now case-insensitive and covers Claude Code names (`Read`, `Grep`, `Glob`, `LS`, `WebFetch`, `WebSearch`), so mixed-batch replanning no longer skips those clients.

### Changed

- Unknown/unstructured agy failures (`agy_execution_error`, including ACP RPC errors) are retryable so the host can rotate credentials; only classified classes stay non-retryable.
- Credential-wide quota cooldowns (`agy_rate_limit`, `agy_quota_exhausted`) are capped at 300 seconds; structured RESOURCE_EXHAUSTED failures without a parsable reset default to a 60-second cooldown and stay retryable, while unstructured quota/rate-limit failures without a reset stay retryable without a cooldown.
- Structured `UNAUTHENTICATED`/`PERMISSION_DENIED` (401/403) are retryable so failover happens before the client sees the error; the text auth heuristic only matches explicit sign-in wording and ignores timeout/telemetry messages.
- `agy_account_home_missing` / `agy_account_home_invalid` are retryable without cooldown.
- Structured `UNAVAILABLE`/`DEADLINE_EXCEEDED`/5xx stay retryable even when the payload says `retryable:false`; the 120s cooldown remains only for recognized capacity failures.
- Model discovery no longer evicts or trims warm conversation workers (it may still start and share a pooled worker) and the model catalog TTL is 15 minutes.
- Local JSX and parameter-tag repairs are composable; `<invoke`/`<function_calls>` counts ignore literal text inside parameter values; duplicate-call rejection accepts duplicates matching the reference batch and only applies the legacy check on extended attempts.
- Schema validation for parsed tool batches now runs even when `acp_recovery_timeout` is disabled.

### Fixed

- A retryable failure of a repair, continuation or replan turn before any output now triggers the normal full-transcript replay instead of surfacing the raw error.

## [0.18.0] - 2026-12-28

### Added

- `skills/cpa-image-gen`: a stdlib-only agent skill for generating and editing raster images through a CPA server's `nano-banana` endpoint (`/v1/images/generations` JSON and `/v1/images/edits` multipart with up to 4 reference images plus an optional mask). Requires an explicit `CPA_API_BASE_URL` and `CPA_API_KEY` issued for that server, uses a Cloudflare-safe User-Agent, refuses cross-origin or downgrade redirects before forwarding the bearer token, decodes `b64_json`, checks the image magic-byte signature against `.png`/`.jpg`/`.jpeg`, and prints only the verified output path.
- Opt-in bounded silent recovery for ACP streams (`acp_recovery_timeout`, default `0s` = disabled): recoverable failures stay inside one client stream, malformed tool batches are corrected in the same session with backoff until the deadline, and rejected-batch exhaustion surfaces a single `request_scoped` 422 instead of parser details (deadline and idle-stream exhaustion keep their `agy_timeout`/`agy_upstream_stream_timeout` outcomes). Mixed prose/tool replies only produce calls after a same-session confirmation that matches the whole ordered batch; required keys and simple scalar types are checked. Mixed prose/tool classification and confirmation are part of this opt-in window; with the default `0s`, prose that mentions tool markup and quoted or closed examples remain ordinary text.
- Keep the ACP session after a rejected client tool batch, so the client's exact retry (nothing streamed) or a follow-up carrying the streamed text (for example "Continue") continues it instead of replaying the whole history into a new, uncached session. Once per lineage; the next prompt notes that no tool from the failed reply ran.
- Opt-in `acp_session_index_file`: a private index (fingerprints and session IDs only) lets retained sessions survive plugin restarts, config reloads and worker eviction through `session/resume`, with a full-replay fallback. Antigravity's prompt cache follows the session ID, so resumed sessions keep their cache.
- Opt-in `acp_repair_parameter_tags`: rewrite damaged parameter tags that still name a declared argument and close explicitly (`<key>v</key>`, `<key">v</parameter>`, `<parameter name="key>v</parameter>`) and a repeated closing wrapper locally before model-assisted repair.

### Changed

- Rejected ACP client tool calls now return HTTP 422 instead of 502 (the default error code is `invalid_tool_call`; exhausted recovery continues to surface `request_scoped` 422), so CLIProxyAPI does not cool down the account or retry the request on another credential before any output is sent.
- Reported usage for ACP requests now covers only the newest turn. Hidden empty-response, tool-repair and mixed-confirmation turns are excluded from the usage returned to CLIProxyAPI for quota and cost accounting; when `acp_cache_metrics_file` is enabled, cumulative turn counts are still logged to plugin stderr.

### Fixed

- Image generation quota exhaustion reported by the `image-generator` subagent (including `session/prompt` RPC errors) is now returned as a retryable 429 `agy_rate_limit` instead of a 502 `agy_image_missing`, while unrelated quota errors keep their own retry timing. Quota failures are not retried internally, so a single failed call does not repeat coordinator turns, and no account-wide cooldown or long `retry_after_seconds` is applied because image quota is model-scoped: another image model variant can still serve while one is exhausted. Upstream image capacity failures (`No capacity available`, HTTP 503) are now returned as retryable 503 `agy_upstream_unavailable` instead of 502 `agy_image_missing`.
- ACP session index checkpoints written during an active turn are now marked `active`: a restart does not apply the idle TTL to active processing, stale active checkpoints are bounded by `maxACPSessionTTL`, and trimming a loaded index records `session_evicted` replay diagnostics.
- Self-corrected trailing batches are no longer blocked by a valid draft nested inside a malformed outer wrapper (for example `<function_calls><invoke_calls></invoke_calls><function_calls>…` plus an apology and a clean final batch). The earlier-batch scan now ignores protocol tags inside code spans and skips past each closed wrapper instead of re-scanning its nested content; standalone earlier parseable batches still block self-correction. Malformed `<invoke_calls_ignore/>` placeholders inside a single wrapper are rejected by `decodeToolFrame` so leading repair runs instead of leaking or dropping them.
- A bare leading `<invoke ...>...</invoke>` block without a `<function_calls>` wrapper (including malformed `<invoke_name=...>` openings and element-style arguments) now enters the normal leading repair path when recovery is enabled instead of being rejected with 422 or leaking as text. Malformed invoke tags are held back from streaming (`mixedTextEnd` treats `_` as a marker boundary). Prose-prefixed and simulated leading cases remain rejected; with recovery disabled, direct bare or malformed leading invokes also keep their prior 422 rejection while mixed prose/tool replies fall back to text.
- A valid closed `<function_calls>` batch followed by stray protocol markup outside the wrapper (for example a bare `<invoke name="vision_analyze">` block) is no longer classified as an example followed by prose and streamed as raw XML text. `decodeToolFrame` now treats trailing protocol markup as a malformed client tool call, so recovery asks the model for a corrected batch (or fails safely with 422) while closed examples followed by ordinary prose or inline-code mentions remain text.
- A single leading `<function_calls>` frame with a malformed invoke opening tag (such as `<invoke_name="terminal">`), no prose and no simulated markers now goes through the normal leading repair path instead of mixed confirmation and read-only replanning. With `acp_recovery_timeout` enabled, the model is asked to return the corrected batch with complete invoke/parameter tags; declined or unsafe replies still end in 422 without dispatch. `decodeToolFrame` also recognizes `<invoke_name=...>` as a malformed client tool call.
- A self-corrected trailing tool batch is no longer rejected when the apology before it mentions protocol tags inside Markdown inline or fenced code spans (for example `` `<parameter name="command">` ``). Those prose examples no longer count as an open parameter, so the clean trailing batch reaches same-session confirmation instead of replanning into a repeated inspection and HTTP 422.
- A self-corrected trailing tool batch that uses explicit element-style arguments (for example `<image_url>`/`<question>` for `vision_analyze`) is normalized locally when `acp_repair_parameter_tags` and stream recovery are enabled, then still requires exact same-session confirmation. The draft and apology are dropped, values are copied byte-for-byte, and simulated drafts or earlier parseable batches stay rejected. This prevents a multi-wrapper mixed reply from exhausting recovery into a 422.
- A mixed-batch confirmation that parses but changes a parameter value is never executed: with recovery enabled, one same-session follow-up asks the model to reply only YES (confirm the exact original reference batch unchanged) or TEXT (decline). YES dispatches the original reference batch, not the altered reply, so long commands that drift when re-emitted no longer exhaust recovery with a 422.
- Accept a mixed-batch confirmation that repeats the reference's shorthand parameter tags when it reproduces every action, name and value exactly; models echo the damaged tag on every retry, which previously exhausted recovery.
- Wait up to 5 seconds before stopping a worker that just finished a turn (shutdown, config reload, eviction): agy persists turns asynchronously, and an early kill made resumed sessions lose most of their cache.
- Recover a self-corrected tool batch: when a model writes a malformed batch (for example a nested `<invoke_calls>` wrapper), apologizes and writes a clean batch at the end of the same reply, the clean batch becomes the reference for the usual same-session confirmation instead of failing the turn with a 422. The draft and the apology are not sent to the client.
- A text-only recovery answer that names a protocol word in prose (for example the `parallel_tool_calls` setting) is no longer rejected as tool markup.
- Continue the kept session when a client records the failed turn as its own assistant notice (for example "Your request was not processed") before the next user message, instead of replaying the whole history (`failure_notice_reuse` in cache metrics).
- Rejected tool batches log their element names (never parameter values, including unclosed values) so malformed shapes can be diagnosed.
- A rejected batch whose argument value contains transcript-looking markup (for example editing a file that defines `<USER_REQUEST>`, `--- message` or literal `</parameter>` text) is treated as argument data and can still be replanned; simulated turns outside parameter values are still rejected without dispatch.

## [0.17.0] - 2026-12-19

### Added

- Opt-in OpenAI-compatible image generation and editing (`/v1/images/generations`, `/v1/images/edits`) via the `nano-banana` model (`image_generation_enabled: true`, default `false`; requires `mode: acp`), backed by `agy`'s built-in `image-generator` subagent, with `image_coordinator_model`, `image_max_concurrency` (default `2`, range `1`–`16`), `max_prompt_bytes` enforcement, PNG/JPEG transcoding, and per-image/per-request output bounds (#105, by @iiimabbie).
- Automatically continue eligible empty or thinking-only ACP replies in the same session without replaying the transcript. `empty_response_repair_attempts` defaults to `1`; set it to `0` to disable continuation (#104, by @chuducandev).

### Fixed

- In `mode: acp`, classify standalone AGY executor stream idle timeout warnings as retryable HTTP 504 errors instead of assistant content, even when split across streaming chunks (#104, by @chuducandev).

## [0.16.0] - 2026-12-19

### Added

- `deny_native_tools` (opt-in, print-routed runs): passes agy a per-run `permissions.deny` list for its shell, file-write, MCP and URL-fetch tools, so an accidental native tool call returns a tool error the model can recover from instead of cancelling the turn (#106).
- Opt-in ACP turn deadlines, all default off (`0s`): `acp_first_response_timeout`, `acp_small_prompt_timeout`, `acp_inactivity_timeout`, and `acp_stream_grace_period`. Native tool progress and non-blank text/thought re-arm the timers, startup keepalives are held only when a first-response deadline is set, and a stalled resident worker is retired into a draining set instead of being reused (#100, by @ivanarifin).
- Opt-in replay/compaction helpers, all default off: `acp_hybrid_staging` (stage only the suffix of oversized text replays, cut at renderer-recorded message boundaries), `acp_reference_repeated_results` (reference byte-identical tool outputs of 4 KiB or more instead of replaying them), and `acp_repair_jsx_spaces` (repair unescaped `{" "}` in declared object/array params, revalidated before acceptance) (#100, by @ivanarifin).
- `acp_cache_metrics_file` (default empty): opt-in, content-free session/cache metrics written to a local file with symlink and shared-file refusal on Unix (#100, by @ivanarifin).

### Fixed

- An empty print-mode turn now names the native tool agy soft-denied (from `denied_actions`) instead of blaming the staged prompt read when the prompt was staged. It suggests `deny_native_tools` only for tools that option covers (#106).
- A reply that finishes a client tool-call block and then keeps going, writing the client's side of the conversation (a fake tool-result header or an echoed tool reminder), is now rejected as a whole. ACP asks the model for a clean replacement through the bounded repair loop; otherwise the request fails with `invalid_tool_call`. Ordinary prose and examples after a block are still treated as text (#101, by @ivanarifin).
- ACP session reuse is now insensitive to tool declaration order: canonical tool specs are sorted before fingerprinting while preserving the tool multiset, so reordered declarations reuse the session and a different tool set still gets a different key (#100, by @ivanarifin).
- Native print-mode token totals now include cache reads on the print parse paths (ACP totals unchanged, no double-count), so reported totals rise where cache reads occur (#100, by @ivanarifin).
- With `auto_disable_tos` enabled, the structured reasons `TOS_VIOLATION_CONTACT_SUPPORT` and `WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT` now disable the matching auth like `TOS_VIOLATION`. A ToS banner without a structured reason still never disables an account; it returns a manual-review error and logs the account home. With the option off, behaviour is unchanged (#97).

## [0.15.0] - 2026-12-15

### Added

- `tool_call_repair_attempts` (default `2`, `0` disables, maximum `5`): in ACP mode, when a client tool call fails to parse, AGY is asked to correct it in the same session before `invalid_tool_call` is returned. The correction prompt includes the parser's reason but not the rejected arguments, and only a tool call that parses can replace the failed reply. Correction turns share the original timeout and can add latency and token usage. The worker stays reserved until repair finishes. Print mode is unchanged (#88, by @chuducandev).
- With `limits_tracking` and `enforce_limits` enabled, a cold or invalidated usage cache now waits up to 750 ms for the shared usage probe before generating. A model is rejected only when it belongs to exactly one quota group whose enabled bucket has zero remaining and a future reset. A slow probe keeps running in the background, and the request is checked against whatever is cached, so it proceeds when no exhaustion is confirmed. A snapshot that has only aged past `limits_refresh_interval` is used while it refreshes in the background. A rate limit now marks only the affected account for refresh (#93, by @ivanarifin).

### Fixed

- ACP prompts that carry staged audio or document attachments now let the model read those files, on both new and reused sessions, and no others. Text-only turns on a new session keep the no-file-access instruction. A reused session keeps the earlier attachment instruction in its history, so later turns may still read those staged files. These instructions are not a filesystem sandbox (#95, by @XuanShine).
- A standalone `⚠ NOT_FOUND (code 404): Requested entity was not found.` reply from AGY is now a retryable `agy_upstream_not_found` error (HTTP 502), not assistant text. Other 404 messages, and replies that continue past the banner, still stream as ordinary text (#92, by @chuducandev).
- When a client disconnects, the plugin keeps the ACP prompt registered and waits up to 3 s for AGY to confirm `session/cancel`. A session that was confirmed cancelled is kept only for an exact retry of the same transcript. This requires that the session has earlier assistant history, produced no answer text and has no staged prompt. Edited requests start fresh. The new turn must match exactly, including whitespace, while earlier messages are compared ignoring whitespace so that echoed replies still match. The minimum `stream_keepalive_interval` is now `2s`; the default stays `15s` (#89, by @chuducandev).

## [0.14.0] - 2026-12-13

### Added

- `acp_defer_stream_start` (default `false`): in ACP streams, keepalives and initial reasoning are held until the first answer text or a validated tool call, so CLIProxyAPI can still retry an eligible capacity, quota or malformed tool call error on another account before any payload is sent. Once buffered reasoning passes 64 KiB, normal streaming resumes. A silent first turn can run into client or proxy idle timeouts, so allow enough idle time (#87, by @ivanarifin).

## [0.13.0] - 2026-12-12

### Added

- OpenAI and Anthropic web search tools enable agy's `search_web` unless disabled by `tool_choice`. Unsupported domain and usage limits return HTTP 400 (#83, by @maxdewald).
- Print mode now forwards `input_audio`, `video_url`/`input_video` and `file`/`input_file` blocks: agy attaches them natively, and staged files stay held until agy exits. Only media from the current turn is staged, so old attachments are not downloaded again on later turns. An attachment that fails to stage becomes `[Attachment unavailable]` and does not fail the request. Image refs in print mode must be `data:image/` or `https://`. In `mode: acp`, video goes to print mode, while audio and documents stay on ACP as resource links. A full ACP replay re-attaches earlier inline (base64 or data URL) attachments. Earlier remote attachments are replaced by a "not reloaded" marker (#58, by @ivanarifin).

### Fixed

- Accounts signed in with `agy` 1.5.30 or later are recognized: the plugin reads the unified OAuth state file when present and falls back to the legacy one, labeling the account with its email (#85, by @ivanarifin).
- A client tool call whose complete JSON object or array argument is missing its parameter end tag is recovered when the value matches the declared schema shape. Free text, truncated or mismatched JSON still fail closed with `invalid_tool_call` (#84, by @XuanShine).
- With `auto_disable_tos` enabled, a structured ToS rejection can fail over within the same request after the plugin confirms no matching auth is still enabled. Streaming can fail over only before the first chunk, including keepalives. Invalid-license errors never disable auth, even with `auto_disable_invalid_license` enabled (#68).

## [0.12.0] - 2026-12-09

### Added

- Per-account cooldown is reserved for a retryable invalid-license rejection: the account is paused until its retry window and its idle `agy acp` worker is retired. Quota and rate-limit errors stay scoped to the affected model or quota group: `checkModelLimits` uses the cached usage of the model's group, the host applies its own model-scoped cooldown, and another group with available quota on the same account remains usable. Transient capacity errors stay model-scoped (#61, by @ivanarifin).
- `acp_max_workers` (default `0` = one resident per account): caps resident `agy acp` workers by evicting idle ones least-recently-used first when a new account starts. Busy workers are never killed, so the cap is soft during bursts and the surplus is reclaimed as turns finish (#61, by @ivanarifin).
- `model_api_max_retries` is passed to every `agy` child as `AGY_CLI_MODEL_API_MAX_RETRIES` when explicitly configured; otherwise the value from the environment is inherited. Set `0` to disable internal retries and fail over immediately, or a higher value to let `agy` retry internally first (#61, by @ivanarifin).

### Fixed

- Antigravity upstream capacity failures (`UNAVAILABLE (code 503): No capacity available ...`) are no longer reported as successful assistant messages. ACP turns that surface the `⚠ ...` capacity banner now return a retryable HTTP 503 even when the failed turn reports usage, so CLIProxyAPI can cool the credential down and retry on another account instead of emitting the banner as model content or an empty HTTP 200. Structured `UNAVAILABLE` errors that `agy` marks as non-retryable no longer force the 120s credential cooldown. The same banner handling recognizes the `⚠ You do not have a valid license of this product ...` notice only as a leading banner. It returns a retryable 503 with a 30s cooldown by default; `auto_disable_invalid_license: true` opts into a terminal result independently of `auto_disable_tos`. The `⚠ Individual quota reached ... Resets in 98h...` banner is now a retryable 429 with the parsed reset delay as the cooldown for the affected model's quota group (other quota groups on the account stay usable) instead of returning the notice as content. The same treatment now covers the `⚠ Antigravity weekly limit ... exhausted; resets at ...` banner, and structured `RESOURCE_EXHAUSTED` errors carry the parsed reset (relative `Resets in ...` or absolute `resets at <RFC3339>`) as `retry_after_seconds`, so CLIProxyAPI cools the credential for the full quota window instead of reusing it seconds later. Accounts that fail Antigravity's eligibility check (`Eligibility check failed ... not eligible for Antigravity`) return `agy_account_not_eligible` with HTTP 403 and a short retryable cooldown. Browser verification can restore access, so eligibility never feeds the Terms of Service disable policy (#56, by @ivanarifin).
- Antigravity Terms of Service violations (`PERMISSION_DENIED`, reason `TOS_VIOLATION`, or the `This service has been disabled in this account for violation of Terms of Service` message) are now reported as `tos_violation` with HTTP 403. CLIProxyAPI treats that code as credential-terminal and disables the account instead of retrying it forever. Configurable with `auto_disable_tos` (default `false`, opt-in); when off, the error is returned as a non-retryable `agy_permission_denied` (HTTP 403) and the credential is not disabled (#56, by @ivanarifin).
- Chat-completions tool calls always include `index`, including the first call (`0`), as the OpenAI streaming format requires. Strict clients previously rejected otherwise valid streams (#78).

## [0.11.0] - 2026-12-08

### Added

- `strip_client_metadata` (default `false`): removes standalone `x-anthropic-billing-header:`, `anthropic-version:` and `anthropic-beta:` lines from `system` and `developer` messages before they reach `agy`, in `print`, `acp` and `count_tokens` alike. String content and text parts (`text`, `input_text`, `output_text`, untyped) are both handled; user, assistant and tool messages are never changed (#75).
- Accounts page: accounts are paginated and can be filtered by email. Usage limits load per account on demand instead of probing every account when the page opens. `GET /v0/management/agy/limits?file=<auth file>` returns one account's limits (#63, by @ivanarifin).

### Changed

- `GET /v0/management/agy/accounts` returns only cached limits by default; add `?limits=1` for the previous behaviour of fetching every signed-in account's limits (#63).

### Fixed

- When `agy usage` reports that an account must be verified, quota refresh returns the non-retryable `agy_validation_required` error, with the Google verification link when one is available, instead of stale quota. The accounts page shows the link, including for cached results (#73, #63, by @ivanarifin).

## [0.10.0] - 2026-12-07

### Added

- Gemini requests that declare Google Search (`googleSearch`, `google_search`, `googleSearchRetrieval`) let the model use agy's built-in `search_web` tool. CLIProxyAPI drops these tools when it translates the request to chat-completions, so the plugin reads them from the original request; other requests keep the no-network policy (#66, by @seiry).
- A Google Search turn for a Gemini client returns `groundingMetadata` (`webSearchQueries`, `groundingChunks`), taken from agy's `search_web` results through a `PostToolUse` hook that the plugin adds to the account home's global agy config, `<account home>/.gemini/config/hooks.json`. Needs an account home managed by the plugin and a Unix host (#66).

### Changed

- ABI: the plugin now declares the `gemini` executor output format next to `chat-completions`. CLIProxyAPI then hands every Gemini request's response to the plugin instead of translating it: replies, streams and `countTokens` (`{"totalTokens": N}`) are rendered in Gemini format, with streamed reasoning summaries as `thought` parts (#66).

### Fixed

- Client tool calls whose arguments held a backslash, such as the regex `\s`, came back as plain text because the model had to hand-escape them as JSON. The model now writes calls in Anthropic's text format, `<function_calls>` holding `<invoke>`/`<parameter>` blocks. The plugin builds the JSON from the schema, keeping values as text when their type is unclear and stripping at most one line break from each edge (#53, by @maxdewald).
- Duplicate or undeclared parameters, and values for a parameter whose schema rules out strings that aren't valid JSON of the right broad kind (object, array, or scalar), leave the whole reply as text. Scalars aren't told apart: `true` passes for an `integer`, and the client still validates against its schema. Prior calls whose arguments aren't valid JSON are replayed verbatim. Parameter tags are reserved and have no escape syntax: text that resembles another declared parameter can still be parsed as one (#53).

### Removed

- The model-side JSON tool-call parser (bare and `tool_calls`-fenced JSON). Start a fresh ACP session if a session primed before the upgrade keeps emitting the old format: those calls now appear as text. The client API still returns standard JSON `tool_calls` (#53).

## [0.9.0] - 2026-12-07

### Added

- `mode: acp` streams `agent_thought_chunk` reasoning summaries as `reasoning_content`, so clients can show the model's thinking (#50).
- `max_prompt_action: trim`: in `mode: acp`, a full prompt over `max_prompt_bytes` drops the oldest middle messages (after the system messages and the first user message) and marks the gap, so the newest messages stay complete without a staged-file read. When trimming cannot fit, or the request has attachments, the full prompt is staged; follow-ups and `mode: print` stage too (#71, based on #48 by @Skeptomenos).
- `acp_session_idle_ttl`, `acp_oneshot_session_ttl` and `acp_session_cache_size` for `mode: acp` session reuse (defaults unchanged: `30m`, `30m`, `256`). Long agent loops can keep their session through long tool runs, and one-shot tool-less turns can expire quickly instead of crowding agent sessions out of the cache. A lowered cache size applies immediately (#69, based on #47 by @Skeptomenos).

### Changed

- A staged prompt is now read in one round: the handoff lists every `read_file` range the file needs and asks `agy` to issue them in parallel, in both modes and for staged ACP follow-ups. Before, `agy` read a chunk, looked at it, then read the rest, which took 2–3 model round trips (#67).

### Fixed

- `mode: acp`: an empty assistant reply no longer closes the session of a conversation with history. The session is kept under the whole submitted turn, so the client's exact retry continues it (the turn's messages are resent with a short note) instead of replaying the whole history. A different follow-up that shares the same history does not continue it (#70, based on #46 by @Skeptomenos).
- `mode: acp` no longer resumes a session that sat idle past its TTL when nothing else had swept the cache; expiry is now checked on lookup, and expired sessions are closed outside the cache lock (#69).

## [0.8.0] - 2026-12-05

### Changed

- Fetch account quotas with the official `agy usage --json` command. Older CLI builds that reject the subcommand fall back to the read-only `/usage` command.

### Fixed

- `mode: acp` now honors `max_prompt_action: stage` (the default): a prompt over `max_prompt_bytes` is written to a private file that `agy` reads in full, instead of being sent inline where `agy` drops its tail and with it the newest user message. A reused session stays reused, and only its new messages are staged. Non-streaming responses report the staged size like `mode: print` (#52).
- The cleanup of abandoned staged prompts no longer removes the file of a turn that is still running, which could happen to turns longer than one hour (`print_timeout` above `1h`) in both modes.
- Model metadata now reports the effort levels advertised by each model’s agy variants (#54).

## [0.7.1] - 2026-11-26

### Fixed

- Omitted `--effort` for `gemini-pro-orchestrator*` models (`gemini-pro-orchestrator`, `gemini-pro-orchestrator-argon`, `gemini-pro-orchestrator-neon`) in `supportsEffort`, preventing `agy` 400 errors on every orchestrator request (#44).

## [0.7.0] - 2026-11-26

### Changed

- Enabled `max_prompt_bytes` (`150000` bytes, `max_prompt_action: stage`; set `max_prompt_bytes: 0` to disable) and `stream_keepalive_interval` (`15s`; set `0s` to disable) by default so large tool-heavy clients like Claude CLI do not hit silent `agy` inline prompt tail truncation out of the box.
- Compacted JSON in `writeToolInstruction` (`tools[]`) and prior `tool_calls` blocks to eliminate whitespace bloat in flattened prompts, and omitted tool-calling instructions from staged handoff prompts when no `tools[]` are declared.

### Added

- `max_prompt_action`: optional `error` mode for `max_prompt_bytes` (keeping `stage` as the default) that rejects oversized prompts with non-retryable HTTP `413` (`request_scoped`) in both `print` and `acp` modes so clients know to compact before retrying (#32).
- `stream_keepalive_interval`: streaming keepalive (`15s` default, minimum `15s`, `0s` disables) that emits no-op content deltas after `agy` initializes a turn, keeping reverse proxies from dropping silent staged turns without touching `finish_reason` or `[DONE]` framing (#32).
- Prompt-size diagnostics: `X-AGY-Prompt-Bytes` header (and `agy_prompt_bytes` metadata) on `mode: print` runs, structured server logs when staging, rejecting (`413` with message/tool counts), or exceeding 150 KB with `max_prompt_bytes: 0`, and staged-specific remediation on `empty_assistant_response` when `agy` blocks reading the staged temp file.
- Copyable Google sign-in URL field and **Copy URL** button in `accounts_page.html` alongside **Open Google sign-in** for cross-profile OAuth login (#42).

### Fixed

- `executor.count_tokens` now measures the built conversation directly without staging temp files to disk or failing under `max_prompt_action: error`, and `promptForTokenCount` preserves the full prompt on staged managed-session resumes and explicit cross-account handoffs.
- Isolated per-account `agy` homes from the Linux desktop D-Bus/Secret Service keyring (`DBUS_SESSION_BUS_ADDRESS=/dev/null`, `SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22`) in `applyAccountEnv` and `startAgyLogin` so each account stores and reads tokens from its own `HOME` (#43).

## [0.6.0] - 2026-11-25

### Changed

- Model discovery now uses `oauth` executor scope (`model.for_auth`) per enabled `agy` auth file rather than `static` scope with a `model_router` self-route (adapted from `@seiry`, #23). Each enabled auth registers models discovered under its own `HOME`, requiring at least one enabled `agy` auth file to serve `agy` models.

### Fixed

- Gemini-format model lists now publish the routable model ID as `Name` and keep the human-readable label in `DisplayName` (adapted from `@seiry`, #23).
- Tool-call arguments are compacted to single-line JSON (`json.Compact`) so pretty-printed multi-line arguments no longer split translated Gemini SSE frames (adapted from `@seiry`, #23).
- Explicit-home auth files (`accounts_dir` / panel logins) deleted in the panel are no longer recreated on restart/reload while their home stays signed in, tracked via `.cpa-auth-file-issued` in each issued account home (process-HOME fallback still auto-creates when no `agy` auth files exist) (adapted from `@seiry`, #23).
- Model catalog refreshes now run outside the catalog lock with per-home caching, singleflight deduplication, short failure backoff, retirement of disabled/removed accounts (including the last account), and zero discovery calls during `model.register`, `model.static`, and `executor.count_tokens` (adapted from `@seiry`, #23).
- Translated streaming routes (Gemini, Claude, Responses) always emit the final usage chunk for `usageMetadata` and cached-token reporting while direct OpenAI routes continue honoring `stream_options.include_usage` (adapted from `@seiry`, #23).

### Added

- Opt-in resident `agy acp` execution mode (`mode: acp`, keeping `mode: print` as the default) with one long-lived `agy acp` stdio process per account `HOME`, `plugin.quiesce` / `plugin.shutdown` lifecycle cleanup, automatic retirement of disabled/removed accounts (including the last account), slash-command safety on follow-up turns, and coexistence with `conversations.go` (`conversation_id` requests stay on `print` mode) and `xhigh`/`max` reasoning efforts (adapted from `@seiry`, #23).
- Transcript-fingerprinted ACP session reuse for prompt-cache hits (`conv_debug_file` for troubleshooting) (adapted from `@seiry`, #23).
- Audio, video, and file attachment support in ACP mode (`input_audio`, `video_url`/`input_video`, `file`/`input_file`) with magic-byte MIME sniffing, PCM16-to-WAV wrapping, SSRF validation on remote URLs (private/loopback/link-local IP blocking and redirect checks), and bounded media cache eviction in `.cliproxy_media` (adapted from `@seiry`, #23).
- `max_prompt_bytes`: opt-in staging for requests larger than the inline prompt that `agy` accepts. `agy` truncates that prompt from the tail, which drops the newest user turn on long conversations; above the threshold the full prompt is written to `os.TempDir()/cliproxy-prompts/<random>` (`0600`, outside `workdir`) and `agy` is asked to read exactly that one file. Disabled by default — the truncation cap is agy-version dependent, so no threshold is assumed (~150000 is a conservative starting point).
- Staged turns are observable rather than silent: non-streaming responses carry `agy_prompt_staged_bytes` in metadata, streaming responses carry `X-AGY-Prompt-Staged`.
- The staged copy keeps the client-tools contract at the top, `count_tokens` still estimates the full prompt, and the file is removed after `agy` exits, on error, and on the cancel/kill paths (leftovers swept after an hour).
- The staging root is validated as user-private: `0700` and owned by the current user on Unix, inside `%LOCALAPPDATA%`/the user profile on Windows (Go cannot inspect Windows ACLs from the stdlib, so a `TEMP`/`TMP` redirected to a shared directory makes staging refuse rather than leak).

## [0.5.1] - 2026-11-25

### Fixed

- Client-side tool-calling contract (`[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]`) is now placed before conversation messages in `buildChatPrompt` so long prompts truncated from the tail do not lose tool definitions (PR #26, contributed by @mengnanquq).
- Tool-call extraction now scans balanced JSON values instead of stopping at the first ` ``` ` fence inside string arguments, unquotes double-encoded JSON string arguments, recovers bare JSON payloads with trailing prose only when `tools[]` are declared, prioritizes leading ` ```json ` fences before searching for ` ```tool_calls ` markers, and falls back cleanly past empty or unnamed bare JSON arrays (PR #27, contributed by @mengnanquq).
- Model-emitted tool names now snap strictly onto advertised tools (exact, case-insensitive, explicit alias table, and delimiter-safe namespace matching on `:`, `/`, `.`) while pinning exact tool names in the prompt instruction (PR #30, contributed by @mengnanquq).
- Model discovery now retains the previous in-memory catalog and an atomic `0600` disk cache under the user cache directory when `agy models` fails, writing the cache only on clean exit (`cmd.Wait() == nil`) (PR #28, contributed by @mengnanquq).
- Streaming execution now raises the NDJSON `bufio.Scanner` line limit from 8 MiB to 32 MiB and propagates `emit()` and `[DONE]` emission errors through `closePluginStream` instead of reporting false success (PR #29, PR #31, contributed by @mengnanquq).

## [0.5.0] - 2026-11-25

### Added

- Support for the `xhigh` and `max` reasoning effort levels in `reasoning_effort` configuration/enum metadata, request payloads, headers, metadata, and model suffixes (`-xhigh`, `-max`, `:xhigh`, `:max`, `(xhigh)`, `(max)`), including `(XHigh)` and `(Max)` model discovery and humanization.
- Unsupported `--effort` selections reported by `agy` now return HTTP 400 (`request_scoped`) instead of cooling down the model as `model_not_found`.

### Fixed

- The Antigravity accounts page can reuse remembered logins from CPAMC builds that use the `enc::v2::` storage format.

## [0.4.0] - 2026-11-23

### Added

- Account-bound Antigravity conversation IDs keep native resumes on the originating account while new chats follow the host's routing strategy. Chat Completions clients can opt in to continuing on another account by replaying a transcript or summary.
- **Hide email addresses** on the Antigravity accounts page also hides account filenames and home paths. The setting stays in the browser.

### Changed

- The accounts page no longer prompts for a second management key. A compatible panel reuses its existing login; private account data and account actions still require authentication.
- Older raw conversation IDs cannot be resumed on managed accounts because they do not identify the owning account. Omit the old ID and send the chat history to start a new session.

### Fixed

- Chat Completions streams no longer double-frame SSE chunks or send a duplicate `[DONE]` event.

## [0.3.2] - 2026-11-19

### Fixed

- Requests where `agy` spends its whole turn on built-in tools (`read_file`, `run_command`) instead of answering no longer return an empty completion with `finish_reason=stop`: the bridge now fails fast with a retryable 502 `empty_assistant_response` for non-streaming requests. For streaming requests, the stream closes with the same `empty_assistant_response` error after the response has started, so clients can retry or fall back to another model instead of looping on an identical empty reply. The bridge preamble also tells `agy` it has no filesystem/shell/network tools for the request and must never answer empty.

### Changed

- CI: lint (gofmt + vet), multi-OS tests, cross-builds, CodeQL scanning, and Dependabot updates for GitHub Actions.

## [0.3.1] - 2026-11-16

### Fixed

- Adding an account on macOS failed with "failed to generate authorization url": `agy` ignores `$BROWSER` there and wraps the sign-in link on screen, so the plugin saw a truncated URL with no `state`. The link is now read from `agy`'s OSC 8 hyperlink, which holds the complete URL.

## [0.3.0] - 2026-11-16

### Added

- Multiple Antigravity accounts: an `agy` auth file can set `home`, and the plugin runs `agy` with `HOME`/`USERPROFILE` set to that directory, so CLIProxyAPI rotates and cools down accounts per credential. Usage limits and `quota.fetch` are tracked per account.
- `accounts_dir` option: every signed-in account home in the directory gets its own auth file in `auth-dir`.
- "Antigravity accounts" page in the CLIProxyAPI management sidebar: lists accounts with their usage limits, and adds, disables and removes accounts.
- `auth_provider` capability: an "Antigravity CLI" card on the management OAuth page. Both it and the sidebar page run the official `agy` sign-in in a new account home and type the pasted Google code into it (Linux and macOS).
- Management route `GET /v0/management/agy/accounts`.

## [0.2.2] - 2026-11-16

### Added

- Automatic binary resolution across standard installation directories when `binary_path` is not in `$PATH` (e.g. non-interactive launchd/GUI environments on macOS, Apple Silicon `/opt/homebrew/bin`, `~/.local/bin/agy`, `~/bin/agy`, user app data, snap, WinGet, Scoop, and Chocolatey).
- User home directory (`~`) tilde expansion support in `binary_path` and `workdir` configurations.

## [0.2.1] - 2026-11-16

### Added

- Auto-synchronization of Antigravity auth card to CLIProxyAPI's `auth-dir`:
  - Automatically detects the active Antigravity OAuth identity from `~/.gemini/antigravity-cli/antigravity-oauth-token`.
  - Provisions `antigravity-<email>.json` with type `agy` in `auth-dir` (or `~/.cli-proxy-api`) during plugin register and reconfigure.
  - Automatically heals empty or missing credential files so CLIProxyAPI's management UI recognizes and displays the Antigravity provider card alongside Claude, Codex, and Opencode-go, complete with live quota management and refresh actions.

## [0.2.0] - 2026-11-16

Requires CLIProxyAPI v8 (tested against v8.0.72).

### Added

- Antigravity usage-limit tracking from `agy /usage` (weekly and 5-hour quota per model group), cached and refreshed every `limits_refresh_interval` and after quota errors:
  - Management API route `GET /v0/management/agy/limits`.
  - `X-AGY-Limit-*` response headers for the requested model's quota group.
  - CLIProxyAPI `quota_provider` capability (`quota.identifier`, `quota.describe`, `quota.fetch`).
  - Optional `enforce_limits` to reject requests for an exhausted group with a retryable 429 before starting `agy`.
- New config fields: `limits_tracking`, `limits_refresh_interval`, `enforce_limits`.

### Changed

- Compatible with CLIProxyAPI v8 (tested against v8.0.72):
  - Declares the `model_router` capability and routes `agy` models to its own executor. v8 has no auth record for `agy`, so requests previously failed with `auth_not_found: no auth available (providers=agy)`. An explicit `agy` auth record keeps the normal credential path.
  - Errors use CLIProxyAPI's routing codes: client payload faults are `request_scoped` (no credential cooldown), unknown models are `model_not_found`, and `enforce_limits` rejections include `retry_after_seconds`.
  - Streaming failures send a structured `error_detail` on `host.stream.close`, keeping their HTTP status (for example 429 for quota errors).
  - Config fields publish their defaults, and `reasoning_effort` is an `enum` field, for the v8 management UI.
  - CLIProxyAPI thinking suffixes such as `agy/gemini-3.8-flash(high)` are honoured when the host passes them through.
- Release builds pin the baseline CPU instruction set (`GOAMD64=v1`, `-march=x86-64` / `GOARM64=v8.0`, `-march=armv8-a`) so the library loads on older CPUs.
- README uses the v8 config key `requests.passthrough-headers`.

### Fixed

- Empty plugin config values (`reasoning_effort: ""`, as written by management clients) keep the default instead of failing to load the plugin.
- Client prompts beginning with `/` were expanded as `agy` slash commands (for example `/usage` or plugin/skill commands); `--disable-slash-commands` is now always passed.
- Removed the `claude-3-7-sonnet-thought` built-in alias, which `agy` rejects as an unknown model.
- Errors are classified from `agy`'s structured `AGY_ERROR` report: quota errors carry `retryable`, unknown models return 404 instead of 502, print and command timeouts return 504, and duplicated or `exit status N` messages are cleaned up.
- The plugin now sets the `retryable` flag on error envelopes.
- Streaming with client tools: a partial tool-call fence (such as a lone `` ` ``) was streamed as raw text before being recognised; text is now held back until the reply can be classified.
- Streaming tool calls with `stream_options.include_usage` lost `finish_reason: "tool_calls"` because it shared a chunk with usage (usage chunks have empty `choices`).
- Staged images are written owner-only (`0700` directory, `0600` files) instead of world-readable.

## [0.1.3] - 2026-09-23

### Added

- Human-readable model display names: automatically formats and humanizes model IDs (e.g. `Gemini 3.8 Flash`, `Claude 3.7 Sonnet`, `GPT-OSS 120B`) across both built-in static models and dynamically discovered `agy models`.
- Suffix-based reasoning effort splitting: automatically extracts `-high`, `-medium`, `-low` suffixes from model request names and maps them to `--effort` while routing to the clean base model name.
- Explicit base model support: enables selecting clean base model IDs (such as `agy/gemini-3.8-flash`) while specifying reasoning effort independently via request body, headers (`X-AGY-Effort`), or colon notation (`agy/default:high`).
- Intelligent reasoning effort fallbacks: automatically applies default reasoning effort (e.g. `high` for Gemini, `medium` for GPT-OSS) for models requiring an effort flag, while omitting `--effort` for models that do not support reasoning effort (e.g. Claude).

## [0.1.2] - 2026-09-22

### Added

- Full-platform build matrix: precompiled Windows binary releases (`windows_amd64.zip` / `cliproxy-antigravity.dll`) alongside Linux (`amd64`, `arm64`) and macOS (`amd64`, `arm64`).
- Strict security hardening and process isolation:
  - Process group lifecycle management (`Setpgid: true` on Unix, `CREATE_NEW_PROCESS_GROUP` on Windows) and Go 1.23+ `cmd.Cancel` hooks ensuring immediate termination of entire process trees upon context timeout or disconnect.
  - Binary allowlist validation: strictly validates `binary_path` against `agy` / `antigravity` executables, preventing arbitrary command invocation and PATH manipulation.
  - Path traversal and filesystem guardrails for configured `workdir`.
  - Added dedicated [SECURITY.md](SECURITY.md) covering the plugin's process sandboxing architecture, threat model, and vulnerability reporting.

## [0.1.1] - 2026-09-20

### Added

- Stdin prompt streaming: requests are now fed to `agy` standard input instead of command-line arguments, removing OS `ARG_MAX` length constraints and keeping prompts private from process listings.
- Multi-turn conversation resumption: pass `conversation_id` in request body or `X-AGY-Conversation-ID` header to resume ongoing sessions with `agy --conversation <id>`.
- Reasoning effort control: map `reasoning_effort` request field, `X-AGY-Effort` header, or model suffix (`agy/model:effort`) to `agy --effort` (`low`, `medium`, `high`).
- Multimodal image staging: base64 images passed via OpenAI `image_url` are automatically decoded, cached in `.cliproxy_cache/images/`, and referenced for `agy`.
- Client-side OpenAI tool calling emulation: parses tool definitions, instructs the model, and translates `tool_calls` responses with `finish_reason: "tool_calls"`.
- Built-in model aliases matching CLIProxyAPI native names: `gemini-3.8-flash-high`, `gemini-3.8-flash-medium`, `gemini-3.8-flash-low`, and `claude-3-7-sonnet-thought`.
- Configurable default reasoning effort in `config.yaml`.

## [0.1.0] - 2026-09-20

### Added

- Initial CLIProxyAPI standard dynamic-library plugin implementation (`cliproxy-antigravity`).
- Official `agy` CLI execution for non-streaming and streaming Chat Completions.
- Dynamic model discovery through `agy models` with `agy/default` fallback.
- OpenAI-compatible usage mapping and SSE streaming.
- Safe permission defaults and configurable sandbox/workdir/timeout options.
- Automated release packaging generating platform zip archives and `checksums.txt` compliant with CLIProxyAPI Plugin Store standards.
- Public contribution, security, licensing, and CI documentation.
