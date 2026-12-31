# CLIProxy Antigravity

A CLIProxyAPI dynamic provider that runs Google's **official Antigravity CLI (`agy`)** instead of reusing Antigravity OAuth tokens or calling private Antigravity endpoints.

The plugin presents `agy` as an OpenAI-compatible Chat Completions provider inside CLIProxyAPI:

```text
OpenAI-compatible client
        |
        v
    CLIProxyAPI
        |
        v
cliproxy-antigravity plugin
        |
        | spawn official CLI with stdin
        v
       agy
        |
        v
Google Antigravity
```

> [!IMPORTANT]
> **Authentication, account sessions, model access, permissions, and communication with Antigravity remain managed by the official agy CLI.**
>
> Unlike alternative proxy integrations that extract, copy, or directly handle Google's OAuth credentials or session tokens, `cliproxy-antigravity` interacts exclusively through the official `agy` CLI's documented headless interface.

> [!NOTE]
> This project is an independent community integration. It is not affiliated with, endorsed by, or sponsored by Google, Antigravity, CLIProxyAPI, or Synara. Provider terms can change. This architecture intentionally uses the documented `agy` headless interface, but users remain responsible for complying with the terms that apply to their accounts and usage.

## Status

**v0.1** features:

- `mode: print` (default): one-shot `agy -p` execution with signed account-bound conversation resumption (`agy.v1.*`), cross-account replay/handoff, and `max_prompt_bytes` oversized prompt staging
- `mode: acp` (opt-in): resident `agy acp` stdio server per account home with transcript-fingerprinted session reuse for prompt cache hits. `acp_max_workers` caps resident workers by evicting idle LRU ones, and an invalid-license cooldown retires that account's worker. Requests with a video attachment in the current turn are routed to `print` mode; a video from an earlier turn does not force it. Audio and file attachments use ACP resource links.
- OpenAI Chat Completions-compatible text, vision, and multimodal requests
- Non-streaming responses through `agy --output-format json` or `agy acp`
- Streaming responses through `agy --output-format stream-json` or `agy acp` (`agent_message_chunk`, plus `agent_thought_chunk` reasoning summaries as `reasoning_content`; print mode has no thought text)
- Prompt streaming via stdin (avoiding OS `ARG_MAX` and command-line length limits)
- Multi-turn conversation resumption through `agy --conversation <id>`
- Reasoning effort control via `agy --effort` (`low`, `medium`, `high`, `xhigh`, `max`)
- Multimodal image support via automatic workspace staging
- OpenAI-compatible image generation and editing (`/v1/images/generations`, `/v1/images/edits`) via the built-in `nano-banana` model (`agy`'s `image-generator` subagent)
- Audio, video, and file attachments (`input_audio`, `video_url`, `file`) staged for `agy` to read natively, with no external decoder or transcription dependency
- Client-side OpenAI `tools[]` calling emulation (`tool_calls`)
- Web search requests (Gemini `googleSearch`, OpenAI and Anthropic `web_search`) served by agy's own `search_web` tool, with `groundingMetadata` for Gemini clients
- Built-in model name aliasing (`gemini-3.8-flash-high`, `gemini-3.8-flash-low`, etc.)
- Antigravity usage-limit tracking (weekly and 5-hour quota per model group) via `agy usage --json`
- Dynamic model discovery through `agy models`
- Antigravity token usage mapped to OpenAI-compatible usage fields
- No Antigravity OAuth/token extraction
- No direct calls to private Antigravity services
- Per-account model discovery (`model.for_auth`, `oauth` scope): each enabled `agy` auth file registers the models its own `HOME` reports

The plugin registers under the provider key **`agy`**, and supports requests addressed to `agy/*`, `antigravity/*`, or unprefixed models.

Requests are served through an enabled `agy` auth file in CLIProxyAPI's `auth-dir` (`type: agy`, `disabled` absent or false, `home` pointing at a signed-in account home, or omitting `home` to use the process `HOME`). Without an enabled `agy` auth file, no `agy` models are registered. Models are discovered per account home via `model.for_auth`, so enabling or disabling accounts in the panel updates the available models. Requests can arrive through any CLIProxyAPI entry protocol (`/v1/chat/completions`, `/v1/messages`, `/v1/responses`); the host translates them to Chat Completions for the plugin.

## Requirements & Platform Support

- CLIProxyAPI v8 with dynamic-library plugin support (tested against v8.0.72)
- The official Antigravity CLI installed and available as `agy` (or `agy.exe` on Windows), or configured via `binary_path`. The banner and model retry behavior target `agy` 1.5.25; check with `agy --version`.
- An authenticated Antigravity CLI session (`agy` should work normally before using the plugin)
- Precompiled binary release assets are provided for all tier-1 supported operating systems:
  - **Linux**: `linux_amd64.zip`, `linux_arm64.zip` (`.so`)
  - **macOS / Darwin**: `darwin_arm64.zip`, `darwin_amd64.zip` (`.dylib`)
  - **Windows**: `windows_amd64.zip` (`.dll`)

For Docker deployments, `agy` must be runnable **inside** the CLIProxyAPI container. You can install it in the image or mount a compatible executable and set `binary_path` to its container path. Persist the account home in a volume so recreating the container does not lose the login. Docker does not change Antigravity’s account or quota restrictions.

See [SECURITY.md](SECURITY.md) for full details on process lifecycle management, process group isolation, and execution sandboxing.

CLIProxyAPI's Linux `no-plugin` build cannot load dynamic-library plugins.

## Install in CLIProxyAPI

### From CLIProxyAPI Plugin Store or Prebuilt Release

Download the archive for your platform from the [Releases](https://github.com/adeebahmad01/cliproxy-antigravity/releases) page or install through CLIProxyAPI:

```bash
# Each archive contains the dynamic library at root:
# Linux: cliproxy-antigravity.so
# macOS: cliproxy-antigravity.dylib
```

Place `cliproxy-antigravity.so` (Linux) or `cliproxy-antigravity.dylib` (macOS) into your CLIProxyAPI `plugins/` directory.

### Build from Source

#### Linux

```bash
CGO_ENABLED=1 go test ./...
CGO_ENABLED=1 go build -buildmode=c-shared -o cliproxy-antigravity.so .
```

#### macOS

```bash
CGO_ENABLED=1 go test ./...
CGO_ENABLED=1 go build -buildmode=c-shared -o cliproxy-antigravity.dylib .
```

You can also run:

```bash
make test
make build
```

### Configuration

1. Ensure the library is located in CLIProxyAPI's plugin directory. The basename must remain `cliproxy-antigravity`.
2. Enable the plugin in `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    cliproxy-antigravity:
      enabled: true
      binary_path: "agy"
      workdir: "/absolute/path/to/your/project"
      mode: "print" # print (default) or acp
      acp_max_workers: 0 # 0 = one resident per account (no cap)
      acp_cache_metrics_file: "" # optional privacy-preserving ACP cache/token JSONL
      tool_call_repair_attempts: 2 # ACP only; 0 disables repair
      tool_call_repair_max_extended: 1 # ACP only; 0 stops unchanged failures after immediate repairs; positive values bound extended rounds
      empty_response_repair_attempts: 1 # ACP only; 0 disables continuation
      print_timeout: "30m"
      dangerously_skip_permissions: false
      sandbox: false
      reasoning_effort: "high" # optional default: low | medium | high | xhigh | max
      limits_tracking: true # track Antigravity usage limits via agy usage --json
      limits_refresh_interval: "1m"
      enforce_limits: false # reject requests with 429 when the model's quota group is exhausted
      auto_disable_tos: false # opt in only for a structured Terms of Service reason
      auto_disable_invalid_license: false # keep license failures retryable by default
      model_api_max_retries: 0 # explicit 0 disables internal retries; omit to inherit the environment
      image_generation_enabled: false # opt in to /v1/images/* via nano-banana (requires mode: acp)
      image_max_concurrency: 2 # max concurrent image generation requests (1-16; 0 uses default 2)
      image_coordinator_model: "" # optional agy model used to invoke image-generator; empty prefers a lightweight model and falls back to the first available session model
```

3. Start CLIProxyAPI and inspect `/v1/models`.

The plugin publishes standard built-in model aliases matching CLIProxyAPI conventions:

```text
gemini-3.8-flash-high
gemini-3.8-flash-medium
gemini-3.8-flash-low
agy/default
nano-banana (when image_generation_enabled: true)
```

When `agy models` succeeds, it also discovers and publishes installed models.

## Example request

Use the same API key and base URL you normally use for CLIProxyAPI:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "gemini-3.8-flash-high",
    "messages": [
      {"role": "user", "content": "Explain what this repository does in one paragraph."}
    ]
  }'
```

Streaming works with the normal Chat Completions shape:

```json
{
  "model": "gemini-3.8-flash-high",
  "stream": true,
  "stream_options": { "include_usage": true },
  "messages": [{ "role": "user", "content": "Write a short Go example." }]
}
```

### Multimodal Vision / Image Support

Clients can pass images using OpenAI-format `image_url` blocks (including base64 data URLs):

```json
{
  "role": "user",
  "content": [
    { "type": "text", "text": "Describe this architecture diagram." },
    {
      "type": "image_url",
      "image_url": { "url": "data:image/png;base64,iVBORw0KGgo..." }
    }
  ]
}
```

The plugin decodes the image and stages it locally into `<workdir>/.cliproxy_cache/images/` for `agy` to inspect.

### Image Generation and Editing

Image generation is opt-in and disabled by default. Set `image_generation_enabled: true` and `mode: acp` in the plugin config to enable `/v1/images/generations` (JSON) and `/v1/images/edits` (JSON or `multipart/form-data`) with the built-in `nano-banana` model (`mode: print` is rejected with HTTP 400).

> **Note:** Image generation retrieves generated files from `agy`'s undocumented internal `~/.gemini/antigravity-cli/brain/<sessionID>/` directory layout, which may change in future `agy` releases without notice.

```bash
curl http://127.0.0.1:8317/v1/images/generations \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "nano-banana",
    "prompt": "A minimalist isometric illustration of a lighthouse at dusk",
    "n": 1,
    "output_format": "png"
  }'
```

For edits, send `image` / `image[]` (up to 4 reference images) and an optional `mask` via `multipart/form-data`, or pass base64 `data:` / `https://` URLs in JSON (`image`: a string or array of strings; `images`: an array of strings or objects; `mask`: a string or object; object entries accept `image_url` (string or `{url}`) or `url`; `file_id` is not supported). `mask` is passed as a best-effort hint to `image-generator` rather than a strict pixel-level inpainting mask. `output_format` supports `png`, `jpeg`, and `jpg` (omit to return the generated image in its native format; `webp` encoding is not supported). Responses return `b64_json` (`response_format: "url"` and streaming are not supported), and `n > 1` generates images sequentially within the request timeout (capped at 20 MiB per image and 32 MiB total raw output per request). Prompts exceeding `max_prompt_bytes` are rejected with HTTP 400. Use `image_max_concurrency` (default `2`, valid range `1`–`16`) to bound concurrent image requests, and set `image_coordinator_model` to pin the `agy` model that invokes the built-in `image-generator` subagent (when empty, auto-selection prefers a lightweight model and falls back to the first available session model if none is present; pin `image_coordinator_model` to avoid falling back to a heavier model).

#### Agent skill: `cpa-image-gen`

The [`skills/cpa-image-gen`](skills/cpa-image-gen/SKILL.md) skill lets coding agents generate and edit images through a CPA server's `nano-banana` endpoint instead of shelling out to a local `agy` CLI. Copy or symlink the `skills/cpa-image-gen` directory into `~/.agents/skills/`, set `CPA_API_BASE_URL` to your trusted CPA server (there is no default endpoint), and set `CPA_API_KEY` to a key issued for that server:

```bash
export CPA_API_BASE_URL="https://your-cpa.example/v1"
export CPA_API_KEY="YOUR_CLIPROXY_API_KEY"
python3 ~/.agents/skills/cpa-image-gen/scripts/generate.py \
  -o public/hero.png \
  -p "Clean editorial illustration of a developer workspace in morning light, minimal style, no text"

python3 ~/.agents/skills/cpa-image-gen/scripts/generate.py \
  -i source.png -o edited.jpg \
  -p "Keep the subject identical. Change the background to a soft studio blue gradient."
```

The script is stdlib-only (Python 3.8+), uses JSON for `/v1/images/generations` and multipart for `/v1/images/edits` (up to 4 references plus optional `--mask`), requests `model: "nano-banana"` without an `agy/` prefix, sets a browser-like `User-Agent` for Cloudflare, refuses cross-origin or downgrade redirects before forwarding the bearer token, checks the returned image's magic-byte signature against the requested `.png`/`.jpg`/`.jpeg` format (not a full decode), and prints only the verified absolute output path. Prefer `CPA_API_KEY` over `--api-key`, because command-line flags can appear in `ps` output and shell history.

### Audio, Video, and File Attachments

Requests with a `video_url` or `input_video` block in the current turn use `print` mode; a video from an earlier turn does not. In ACP mode, `input_audio`, `file`, and `input_file` blocks use resource links. In print mode, the plugin references staged attachments with `@path` mentions. Both modes stage the files under `<workdir>/.cliproxy_media/` (or `.cliproxy_media/` in the system temp directory when `workdir` is empty) and let `agy` read them without an external decoder. Print mode stages audio, video, and files only from the current turn, including when it resumes after a tool call. When ACP replays a full conversation (for example after a session miss), it also stages earlier inline (base64 or data URL) audio, video, and files as resource links; earlier remote URLs leave a placeholder and are not fetched again. Print mode accepts inline image data URLs and remote HTTPS images, not client-supplied local paths. Earlier inline images can be replayed from the request; earlier image URLs leave a placeholder and are not fetched again. In print mode, if a current attachment cannot be staged, the text and any usable attachments still reach `agy`. Token counting does not fetch or stage attachments.

In ACP, the prompt lists staged resource links on both initial and reused turns and instructs the model to read only those files. When a prompt exceeds `max_prompt_bytes` and is staged, the handoff names the request file and retains the same attachment list. Text-only requests do not receive this media permission. This is a prompt instruction, not a filesystem sandbox.

```json
{
  "role": "user",
  "content": [
    { "type": "text", "text": "What does the video say?" },
    {
      "type": "video_url",
      "video_url": { "url": "data:video/mp4;base64,AAAA..." }
    }
  ]
}
```

`video_url` and `file.file_data` accept base64/data URLs, and `input_audio.data` accepts raw base64 or an audio data URL; `video_url.url` and `file.file_url` also accept remote HTTPS URLs. Audio, video, and file attachments are capped at 100 MB; print-mode images are capped at 20 MB. Unused staged files become eligible for removal after 24 hours, but expiry is checked only when another attachment is staged in the same directory, so files can remain until then. The plugin's prompts instruct `agy` to read only the listed attachments and, for oversized requests, the staged request file. The attachments are not fetched again when the request is staged. This is prompt guidance, not a filesystem allowlist or sandbox.

### Client-Side Tool Calling

When client applications (like Cline, RooCode, or Cursor) provide OpenAI `tools[]`, the plugin activates structured tool-calling mode. If the model invokes a tool, the response returns standard OpenAI `tool_calls`:

```json
{
  "choices": [
    {
      "finish_reason": "tool_calls",
      "message": {
        "role": "assistant",
        "tool_calls": [
          {
            "id": "call_12345_0",
            "type": "function",
            "function": {
              "name": "get_weather",
              "arguments": "{\"location\":\"Paris\"}"
            }
          }
        ]
      }
    }
  ]
}
```

The client application can execute the function and pass the result back with `role: "tool"`.

The model emits an internal `<function_calls>` block; the client API still uses JSON. Parameter names must be listed in the tool's `parameters.properties` and may appear only once per call. Duplicate or undeclared parameters, and values for a parameter whose schema rules out strings that aren't valid JSON of the right broad kind (object, array, or scalar, such as `oops` for an `integer`), cause a recognizable, leading tool attempt to return `invalid_tool_call` instead of emitting raw markup or running any of the calls. Ordinary prose and quoted examples outside a leading tool attempt remain text; with `acp_recovery_timeout` disabled (the default), mixed prose/tool replies are also left as text instead of entering confirmation. This applies to any client using the bridge, in print and ACP modes. The plugin doesn't tell scalar types apart (`true` passes for an `integer`) or validate nested values; the client still validates arguments against its schema. Parameter tags are reserved: there is no way to escape a literal `</parameter>` inside a value, and text that looks like a second declared parameter can be interpreted as one. One leading and one trailing line break (LF or CRLF) are removed from each value; other whitespace is preserved in string values.

### Empty ACP replies

When an inline turn ends normally but produces no answer or client call, the plugin can ask the same session to finish without replaying the transcript. It skips continuation after observed native tool activity or permission requests, staged prompts, web search, cancellation, refusal, unknown stop reasons, or delivered answer text. Activity detection depends on the events the CLI reports; set `empty_response_repair_attempts: 0` if extra turns are undesirable. A malformed continuation can still use the separate client tool repair budget.

Empty-turn logs include a normalized stop reason, thought byte count and activity counts, not prompt or tool content. A standalone AGY executor stream idle timeout warning is a retryable upstream timeout (504 before streaming starts), not an empty reply. It does not trigger continuation.

### Web search

Gemini `googleSearch`, `google_search`, and `googleSearchRetrieval` enable agy's `search_web`. OpenAI `web_search` / `web_search_preview` and Anthropic `web_search_20250305` respect `tool_choice` (`"none"` or `{"type":"none"}`) and cite URLs in text. Active search tools with `max_uses`, `allowed_domains`, or `blocked_domains` (including under `filters`) return HTTP 400: agy cannot enforce them.

Every other request keeps the default policy, which tells the model it has no network tools. Search requests still forbid filesystem, shell, editor, browser, and URL-fetching tools, and `search_web` needs no permission grant, so `dangerously_skip_permissions` stays off. In `mode: acp`, a turn with search never continues a session opened without it, and the other way round.

Gemini clients get their reply in Gemini format straight from the plugin, so a search turn carries `candidates[0].groundingMetadata` with `webSearchQueries` and `groundingChunks` (`web.uri` is the Google grounding redirect URL, `web.title` the source domain). In a stream it arrives on the chunk that has `finishReason`. Responses carry no `groundingSupports` or `searchEntryPoint`: agy's citation markers refer to its search summary, not to the final answer.

agy reports search results only to hooks. For a Gemini search turn, the plugin adds a `PostToolUse` hook for `search_web` to the global agy config of the account home it runs, `<account home>/.gemini/config/hooks.json`, under the key `cliproxy-antigravity-search`. The project in `workdir` is never touched. The plugin keeps the other entries in that file and their order, the file mode, and a symlink's target; a file that is not a JSON object is left alone, and grounding is then off. The hook copies each result into a private directory under the staging directory. Each search turn, Gemini or not, removes its records when it ends, whether it succeeded or failed, and reports only results recorded since it started. Grounding needs an account home managed by the plugin (`agy` accounts added through the plugin) and a Unix host; without them, search still works and the answer cites its URLs in the text.

Declaring the `gemini` output format applies to every Gemini request, not only search: replies, streams and `countTokens` (`{"totalTokens": N}`) are rendered in Gemini format by the plugin, and streamed reasoning summaries arrive as `thought` parts, as CLIProxyAPI's own translator renders them.

### Conversation Resumption

On `/v1/chat/completions`, save the `conversation_id` returned in the JSON response or in the final stream chunk. Pass it back in the JSON body or via `X-AGY-Conversation-ID` to resume on the same account:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -d '{
    "model": "agy/gemini-3.8-flash-high",
    "conversation_id": "YOUR_PREVIOUS_CONVERSATION_ID",
    "messages": [
      {"role": "user", "content": "What was the previous answer?"}
    ]
  }'
```

The plugin sends only the new turn to `agy`. It won't resume an account's native session on a different account, even if the original account is disabled or out of quota. Legacy raw session IDs still work with the direct, default-HOME login. With managed accounts, omit a legacy ID and send the history once to get a new, account-bound ID.

Clients that always send the full `messages` history can leave out the ID. Each request then starts a fresh native session and follows the configured account routing strategy.

#### Continue on another account

Send the saved ID with `X-AGY-Continue-On-Another-Account: true`, plus either the prior conversation in `messages` or an `agy_replay_summary` and the latest turn:

```bash
curl http://127.0.0.1:8317/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer YOUR_CLIPROXY_API_KEY' \
  -H 'X-AGY-Continue-On-Another-Account: true' \
  -d '{
    "model": "agy/gemini-3.8-flash-high",
    "conversation_id": "YOUR_PREVIOUS_CONVERSATION_ID",
    "agy_replay_summary": "We compared two designs and chose the simpler one.",
    "messages": [{"role": "user", "content": "What should I implement first?"}]
  }'
```

This starts a new native session on a different eligible account. It replays only the context you supply; it does not move files, settings, or native session state. Save the **replacement** `conversation_id` and omit the handoff header on later turns. If no other account can serve the model, the request fails rather than starting over on the original account. The management page manages accounts, not chats; a chat client can use this API to offer its own handoff action.

Account-bound IDs are signed by this proxy. Keep its user-config `cliproxy-antigravity/conversation.key` file across reinstalls or moves if you need existing IDs to work, along with the original account homes. CLIProxyAPI currently activates only one scheduler plugin; Antigravity's scheduler must be active for reliable account selection on native resumes and handoffs.

### Reasoning Effort

Reasoning effort can be configured via:

1. **Embedded Model Suffix**: Selecting models like `gemini-4-hydrogen-xhigh`, `gemini-3.8-flash-high`, `gemini-3.8-flash-medium`, or `gemini-3.8-flash-low` automatically splits the last part (`low`, `medium`, `high`, `xhigh`, `max`) into reasoning effort and routes to the clean base model (`gemini-4-hydrogen`, `gemini-3.8-flash`).
2. **Base Model Selection**: Selecting clean base models directly (e.g. `agy/gemini-4-hydrogen`, `agy/gemini-3.8-flash`, `agy/gpt-oss-120b`) and configuring reasoning effort via UI selectors or request body (`"reasoning_effort": "low" | "medium" | "high" | "xhigh" | "max"`).
3. **Explicit Overrides**: CLIProxyAPI thinking suffixes such as `agy/gemini-4-hydrogen(xhigh)`, or colon suffixes such as `agy/gemini-4-hydrogen:max`, `agy/gemini-3.8-flash:high`, and `agy/default:xhigh`.
4. **Headers & Metadata**: Request headers (`X-AGY-Effort`, `X-Reasoning-Effort`) or metadata fields.
5. **Intelligent Fallbacks**: If no effort is specified for models requiring an effort flag, sensible defaults (such as `high` for Gemini and `medium` for GPT-OSS) are applied automatically, while models that do not support reasoning effort (such as Claude) safely omit the flag. Requested levels must be supported by the target model.

## How requests are executed

For a non-streaming request the plugin runs:

```bash
printf "%s" "<prompt>" | agy --output-format json --print-timeout 30m --disable-slash-commands [--conversation <id>] [--effort <effort>] [--model <model>]
```

For a streaming request it runs:

```bash
printf "%s" "<prompt>" | agy --output-format stream-json --print-timeout 30m --disable-slash-commands [--conversation <id>] [--effort <effort>] [--model <model>]
```

The prompt is piped directly to `agy`'s standard input rather than passed as a command-line argument, preventing issues with command-line length limits (`ARG_MAX`) and keeping prompt contents private from system process tables.

`--disable-slash-commands` is always passed so that client text such as `/usage` or a plugin command is treated as a plain prompt and never expanded into an `agy` slash command or skill.

## Configuration

### Trying the ACP changes together

The following is an **opt-in trial profile**, not a change to the defaults. Merge these fields under `plugins.configs.cliproxy-antigravity` in a test instance:

```yaml
mode: acp
acp_defer_stream_start: true
acp_stream_grace_period: "3s"
acp_first_response_timeout: "45s"
acp_small_prompt_timeout: "25s"
acp_inactivity_timeout: "60s"
max_prompt_action: stage
acp_hybrid_staging: true
acp_reference_repeated_results: true
acp_repair_jsx_spaces: true
tool_call_repair_attempts: 2
tool_call_repair_max_extended: 1 # 0 stops unchanged failures after the immediate repair budget
empty_response_repair_attempts: 1
# acp_cache_metrics_file: "/absolute/private/directory/acp-cache.jsonl"
```

- **Streaming:** choose `0s` for the grace period if preserving early failover matters more than showing reasoning. A positive value releases only real upstream reasoning, not a synthetic heartbeat. A tool call is still buffered until parsed. First visible answer, first reasoning and total duration are different measurements.
- **Timeouts:** the deadlines apply per prompt attempt, not to the whole client request. Progress resets the inactivity deadline, not the overall command timeout. Initial keepalives are held while waiting for first progress. A watchdog timeout requests cancellation and detaches the affected resident from the pool; existing active turns drain before shutdown. Cancellation and close can add time. Replacement attempts can cost quota. Set the three deadlines to `0s` to disable them.
- **Prompt handling:** hybrid delivery uses the existing private staging directory and permission model. Keep permission checks enabled. Repeated-result references change what the model reads; test literal output and tool quality before broad rollout. No automatic summarization or context trimming is enabled by this profile.
- **Measurement:** use a private directory and rotate the optional JSONL log externally. The writer skips symlinks, non-regular files and, on Unix, existing files with group/other permissions. These metrics are separate from `conv_debug_file`, which **does** contain message excerpts. A session hit means the plugin sent a continuation, not that the upstream served a cache hit. For a weighted cache rate, divide the sum of cached tokens by the sum of prompt tokens over records with available usage. This is not a quota or cost estimate.

Without the new options, reordered declarations of the same tools can reuse a session, disabled conversation debugging avoids building transcript descriptions, and native print usage includes cache reads in the OpenAI prompt count. The last change may increase reported token totals; it does not cause extra inference.

### Field reference

| Field                            | Default  | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| -------------------------------- | -------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `binary_path`                    | `agy`    | Official Antigravity CLI executable or absolute path.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `workdir`                        | empty    | Working directory given to the `agy` process. Set this to the project that Antigravity is allowed to work in.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `print_timeout`                  | `30m`    | Passed to `--print-timeout`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `dangerously_skip_permissions`   | `false`  | Adds `--dangerously-skip-permissions`. This auto-approves all Antigravity tool permission requests.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `deny_native_tools`              | `false`  | Print-routed runs only (`mode: print`, and `mode: acp` turns that continue a `conversation_id`), ignored when `dangerously_skip_permissions` is set. Passes `--settings` with a `permissions.deny` list for agy's shell, file-write, MCP and URL-fetch tools, on every turn including web-search turns. In print mode an un-denied tool that needs confirmation cancels the whole turn with an empty reply; a deny rule returns a tool error so the model can recover in the same turn. `permissions.allow` from `settings.json` (for example the staged-prompt read) still applies, but this list replaces `permissions.deny` for the run, so any deny rules of your own (for example a `read_file` rule over secrets) do not apply while it is on. Needs an agy that accepts `--settings` (tested on 1.5.30).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `sandbox`                        | `false`  | Adds Antigravity's `--sandbox` flag.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `reasoning_effort`               | empty    | Default reasoning effort passed to `--effort` (`low`, `medium`, `high`, `xhigh`, `max`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `limits_tracking`                | `true`   | Track Antigravity usage limits by running `agy usage --json` (no tokens consumed).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `limits_refresh_interval`        | `1m`     | How long cached limits stay fresh (minimum `10s`). A generation rate-limit error marks only that account for refresh on the next lookup.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `enforce_limits`                 | `false`  | Reject requests with HTTP 429 (`agy_quota_exhausted`, retryable) when the model's quota group is known to be exhausted, without starting generation. Off by default because paid plans may continue on AI credits after a limit is reached.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `model_api_max_retries`          | unset    | Inherits `AGY_CLI_MODEL_API_MAX_RETRIES` unless explicitly configured. Setting `0` disables internal retries.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `auto_disable_tos`               | `false`  | For a structured `TOS_VIOLATION`, `SERVICE_SUSPENDED`, `TOS_VIOLATION_CONTACT_SUPPORT` or `WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT` rejection, ask the host to disable matching `agy` auth for the explicit account `home`. Return `agy_tos_disabled` (retryable HTTP 503) only after confirming that at least one matching record exists and none remain enabled. Otherwise return the original `tos_violation` (HTTP 403). In streaming mode, the host can retry within the same request only before the first chunk, including a keepalive. Plain-text banners and eligibility rejections do not disable credentials. When this option is on, a ToS banner without a structured reason keeps `agy_permission_denied` (HTTP 403), logs the account home, and adds a note to the error saying that the account was left enabled for manual review.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `auto_disable_invalid_license`   | `false`  | A recognized invalid-license banner returns `agy_license_unavailable` (retryable HTTP 503, 30-second cooldown) by default. Set to `true` to return a non-retryable HTTP 403 instead. Despite the setting name, neither result disables the credential, regardless of `auto_disable_tos`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `max_prompt_bytes`               | `150000` | Threshold in bytes above which `max_prompt_action` triggers (`stage` or `error`, in both `print` and `acp` modes), instead of letting `agy` truncate the prompt tail (`0` disables). `agy` accepts roughly 190–198 KB of inline prompt on the tested version and drops the tail beyond it, which loses the newest user turn. In `stage` mode, requires the active agy permission mode to allow reading the staged path (auto mode does since 1.5.14; `ask` rules or older CLIs may block it), reports `agy_prompt_bytes` / `agy_prompt_staged_bytes` (metadata) and `X-AGY-Prompt-Bytes` / `X-AGY-Prompt-Staged` (headers), and validates a private staging root (`0700` owned by the current user on Unix; inside `%LOCALAPPDATA%` or the user profile on Windows — if `TEMP`/`TMP` points at a shared directory, staging refuses to run). `mode: acp` stages the full prompt, or only the new messages when it continues a reused session; it reports the staged size on non-streaming responses only, and it cancels a permission prompt for that read like any other unless `dangerously_skip_permissions` is set.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `max_prompt_action`              | `stage`  | Action when a built prompt exceeds `max_prompt_bytes`: `stage` (default, write to a private temp file that `agy` reads in full), `error` (reject with non-retryable HTTP `413` `request_scoped` so the client compacts before retrying), or `trim`. With `trim`, a full `mode: acp` prompt drops the oldest messages after the system messages and the first user message until it fits, and marks the gap with a note; the newest messages stay complete and no file read round is needed. If the kept head and the newest message alone are still over the limit, or the request carries attachments, the full prompt is staged as with `stage`. Follow-ups on a reused session and `mode: print` also stage. Ignored when `max_prompt_bytes` is `0`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `acp_recovery_timeout`           | `0s`     | Opt in to bounded background recovery for ACP streams (e.g. `180s`). Omitted or zero disables additional recovery and mixed prose/tool confirmation, not existing repair settings; prose that mentions tool markup and quoted or closed examples remain text. The window starts on the first failure and is shared across retries within one plugin invocation. Earlier request deadlines, cancellation and retry limits still apply. CPA controls pre-output account failover; a new account invocation has its own window. One extra replay is allowed for a confirmed upstream idle banner before output and without native actions. After the configured immediate attempts, eligible malformed tool batches continue in the same session with 1, 2, 4, 8, then 16 seconds between attempts until the deadline. This can consume additional quota. If consecutive leading XML batches still fail at the same invocation after the first call, recovery can discard the entire batch after immediate repairs and request one new, validated read-only inspection in the same session. No partial batch is dispatched. The retry decision is independent of parser error names. Rejected calls and empty corrections share a deadline; simulated transcripts, non-call text during correction and unsafe confirmations stop recovery. Native actions stop replay, confirmation and regeneration of the rejected batch; one fresh read-only inspection is still allowed after eligible native activity when the turn ended with `end_turn` and recorded no permission request or unsupported agent request. A mixed confirmation must match the original actions in order. Required keys and simple scalar types are checked for ACP tool recovery; nested schema validation remains the client’s responsibility. |
| `acp_repair_parameter_tags`      | `false`  | Before asking the model to repair a rejected client tool batch, rewrite damaged parameter tags locally: `<key>value</key>`, `<key">value</parameter>`, `<parameter name="key>value</parameter>` and a repeated closing `</function_calls>`. Only tags at parameter boundaries are touched, only for arguments the invoked tool declares, and only when an explicit closing tag ends the value; values are copied unchanged and the result must pass the normal parser (and, with recovery enabled, the required-key and type check). Anything else still goes to model-assisted repair.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `acp_session_index_file`         | `""`     | Optional path to a private JSON index (`0600`, transcript fingerprints and agy session IDs only) of retained ACP sessions. Antigravity's prompt cache follows the session ID rather than the `agy acp` process, so with an index a retained session survives a plugin restart, a config reload or a worker eviction: the next matching turn reopens it with `session/resume` (and the requested model) instead of replaying the whole transcript into a new, uncached session. The session taken for an in-flight turn stays in the index until that turn finishes, so a restart during the turn can still resume it. A failed resume falls back to the full replay. When re-enabling the index after turns ran with it disabled, use a fresh private index path so stale records are not imported. Do not place the file in CLIProxyAPI's `auth-dir`. agy writes a finished turn to disk asynchronously, so on shutdown the plugin waits up to 5 seconds for workers that finished a turn recently. A process manager that signals the whole process tree (for example pm2's default `treekill`) interrupts agy's own shutdown and leaves sessions that resume with most of their cache lost: run CLIProxyAPI with `pm2 ... --no-treekill --kill-timeout 10000` or equivalent.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `acp_stream_grace_period`        | `0s`     | With deferred ACP streaming, release buffered reasoning after this delay from prompt start, or when it first arrives if later. No synthetic progress or early tool arguments. Ordinary answers still stream immediately. Once output is sent the host cannot transparently fail over on later errors. Zero preserves normal deferral.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `acp_defer_stream_start`         | `false`  | In ACP streams, delay keepalives and buffer initial reasoning until the first answer text or a validated tool call. This lets CLIProxyAPI retry eligible errors (e.g. quota, capacity or malformed tool calls) before any payload is sent. Above 64 KiB of reasoning, normal streaming resumes. No plugin-side retries are added. Host retry limits and account availability still apply. Allow enough client/proxy idle time for a silent first turn and retries.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `stream_keepalive_interval`      | `15s`    | Shorter intervals can surface failed writes sooner but commit the stream earlier. ACP waits up to 3s after sending cancel. Only confirmed cancellations without answer text or staged prompts and with prior assistant history qualify for exact retry reuse. Optional duration (minimum `2s`; `0s` disables) to emit no-op streaming content deltas (`""`) while waiting on `agy` after turn initialization, preventing idle client or reverse-proxy timeouts on long staged turns.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `mode`                           | `print`  | Execution mode: `print` (default, spawns `agy -p` per request) or `acp` (keeps a resident `agy acp` process per enabled account home and reuses matching sessions by transcript fingerprint to hit Antigravity's prompt cache). Requests with a `conversation_id` or a video attachment in the current turn use `print` mode. Audio and document attachments can stay on ACP as resource links.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `empty_response_repair_attempts` | `1`      | Extra buffered same-session ACP turns after an empty or thinking-only `end_turn` (0–5; 0 disables). Shares the original deadline. Adds latency and can consume quota. For multi-turn ACP requests, client usage reflects the last reported turn, not the sum of overlapping prompts. With `acp_cache_metrics_file` enabled, cumulative counts are separately logged to plugin stderr.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `tool_call_repair_attempts`      | `2`      | Extra same-session ACP turns for rejected tool calls before any answer text or calls have been sent (0–5). Uses the original timeout. Only a parsed tool call can replace the rejected reply. Additional turns can incur token charges.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `tool_call_repair_max_extended`  | `0`      | Opt-in cap (0–10) on extended ACP tool-call repair and inspection replanning rounds beyond `tool_call_repair_attempts`; `0` keeps the `acp_recovery_timeout` deadline as the only limit (the default). When set, repeated identical failures stop after the immediate budget and extended rounds stop after this many additional attempts.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `acp_max_workers`                | `0`      | Cap resident `agy acp` workers. When a new account pushes the pool over the cap, idle workers are evicted least-recently-used first; busy workers are never killed, so the cap is soft during bursty fan-out. `0` keeps one resident per account (the historical behavior).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `conv_debug_file`                | empty    | Optional JSONL log file path for troubleshooting ACP session lookup/store fingerprints (contains message excerpts; enable only during short debugging sessions).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `acp_repair_jsx_spaces`          | `false`  | With ACP tool repair enabled, try escaping the quotes in literal JSX `{" "}` inside malformed JSON strings in explicitly closed object/array parameters. Reparse the entire batch before accepting it. Other failures use the existing model-assisted repair path. This is not general JSON repair or full JSON Schema validation.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `acp_reference_repeated_results` | `false`  | Experimental. Within a single all-text tool result batch on a reused ACP turn (`stage` mode), or on oversized text-only hybrid ACP replays, replace exact duplicate plain-text tool bodies of at least 4096 bytes with references to their first message. Retains all headers, tool calls and original session keys. Changes the model-visible representation; disable for literal transcript reproduction.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `acp_small_prompt_timeout`       | `0s`     | Optional shorter first-progress deadline for fresh inline text-only prompts up to 120000 bytes when the normal first-response timer is enabled. Does not shorten a warm session, replay, repair or staged request. Zero inherits the normal deadline.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `acp_first_response_timeout`     | `0s`     | Optional ACP prompt deadline until the first nonblank answer, thought or tool event. Zero disables. Use with deferred streaming to allow failover before sending any payload.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `acp_inactivity_timeout`         | `0s`     | Optional maximum gap after first progress. Usage notifications and whitespace do not reset the timer. Each repair prompt gets its own timer within the existing overall deadline. Expiry cancels and discards the session; streams already sent cannot transparently fail over. With cache metrics enabled, the server log includes per-turn timing and byte counts, not prompt text.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `acp_hybrid_staging`             | `false`  | Experimental: in ACP `stage` mode, keep the tool contract and complete leading messages inline for oversized text-only replays. The remaining messages go in one private file. Falls back to normal staging for attachments, reused turns, or insufficient inline space. Requires the same file-read permissions as staging.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `acp_cache_metrics_file`         | empty    | Optional JSONL log for successful initial ACP calls, before any tool repair. `cache` records `fresh`, `lookup_reuse`, `retry_reuse`, `full_replay` (lookup miss), or `retry_full_replay` (fallback). Every `full_replay` / `retry_full_replay` record carries `replay_reason` (`no_session`, `lookup_miss`, `prefix_mismatch`, `compaction_detected`, `account_switched`, `scope_changed`, `session_evicted`, `worker_lost`, or `error_reset`). Prompt mismatches also carry a hash/index-only `divergence` (`system`, `tools`, `messages`, or `scope`), plus `divergence_index` and `divergence_hash` when available. A reused session does not guarantee upstream cache reads. Compare `cached_tokens` with `prompt_tokens` (includes cache reads). Reused turns include idle time since retention, inline follow-up bytes, duplicate bytes saved, and the previous turn’s prompt and cache counts when available. `worker_evictions` is the cumulative number of idle resident workers evicted by `acp_max_workers`. Usage missing from ACP is marked unavailable rather than reported as zero. Records contain no message text, IDs, paths, or secrets, but include short unsalted 48-bit hashes of message, tool, scope and divergence data for diagnostics; treat the file as sensitive. Off by default.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `acp_session_idle_ttl`           | `30m`    | `mode: acp`: how long an idle session of a request that declared `tools` stays open for reuse (`10s`–`168h`). Agent loops can sit for a long time on a slow command or at their prompt; once the session is gone, the next turn replays the whole history. Expiry is checked on lookup as well as when a session is stored.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `acp_oneshot_session_ttl`        | `30m`    | `mode: acp`: the same for tool-less turns, which are usually single prompts (for example `agy`'s own safety rater). A short value keeps them from filling the session cache.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `acp_session_cache_size`         | `256`    | `mode: acp`: most sessions kept for reuse; the least recently used is closed first (`16`–`10000`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `strip_client_metadata`          | `false`  | Opt-in removal of standalone `x-anthropic-billing-header:`, `anthropic-version:`, and `anthropic-beta:` lines from `system` and `developer` messages, applied the same way in `print`, `acp`, and `count_tokens`. User messages and the rest of the system prompt are left as is.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `accounts_dir`                   | empty    | Directory holding one agy home per account. Accounts added from the panel go here (`~/.agy-accounts` when empty). See [Multiple accounts](#multiple-accounts).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |

### Usage limits

Antigravity groups models (for example _Gemini Models_ and _Claude and GPT models_) and gives every group a weekly limit and a 5-hour limit. With `limits_tracking` enabled the plugin reads them from `agy usage --json` (or `/usage` in print mode on older CLI builds) and surfaces them in three places:

- **Management API** — `GET /v0/management/agy/limits` (requires the CLIProxyAPI management key; add `?refresh=1` to bypass the cache):

  ```json
  {
    "provider": "agy",
    "tracking": true,
    "fetched_at": "2026-11-15T14:20:00Z",
    "groups": [
      {
        "name": "Gemini Models",
        "description": "Models within this group: Gemini 3.8 Flash",
        "buckets": [
          {
            "id": "gemini-weekly",
            "window": "weekly",
            "remaining_fraction": 0.93,
            "reset_time": "2026-11-21T06:20:27Z"
          },
          {
            "id": "gemini-5h",
            "window": "5h",
            "remaining_fraction": 1,
            "reset_time": "2026-11-15T19:16:01Z"
          }
        ]
      }
    ]
  }
  ```

  Add `?file=<auth file name>` (for example `?file=agy-alice.json`) for one account's limits. `GET /v0/management/agy/accounts` lists accounts with only their cached limits; add `?limits=1` to fetch every signed-in account's limits as well (this runs `agy` for each account).

- **Response headers** on every completion, for the requested model's group: `X-AGY-Limit-Group`, `X-AGY-Limit-Weekly-Remaining`, `X-AGY-Limit-Weekly-Reset`, `X-AGY-Limit-5h-Remaining`, `X-AGY-Limit-5h-Reset`. CLIProxyAPI forwards them to clients only when `requests.passthrough-headers: true` is set (`passthrough-headers: true` in legacy config files).
- **CLIProxyAPI quota API** — the plugin implements the `quota_provider` capability (`quota.fetch`), so the host's `/v0/management/quota/*` and `/v0/management/plugins/cliproxy-antigravity/quota` endpoints work for any auth record whose provider is `agy` (they require an `auth_index`).

If `agy usage` reports that the account must be verified, quota refresh returns the non-retryable `agy_validation_required` plugin error instead of stale quota. The message includes the Google verification link if `agy` supplies a valid one. This does not disable the account or change chat handling. How this error appears in the native panel is up to the CLIProxyAPI host and UI.

With both `limits_tracking` and `enforce_limits` enabled, ACP and print requests (streaming or not) check quota before generation. The plugin matches the native model against the explicit `Models within this group:` list, ignoring known effort and thinking suffixes. A zero remaining fraction in an enabled bucket with a future reset blocks every listed model for that account. Unknown or ambiguous models and prefix-only matches are not blocked. A generic 429 or capacity error alone cannot establish group exhaustion.

On a cold or stale cache, requests wait up to 750 ms for a shared usage probe. If the probe is slow or fails, the plugin uses the last known limits until their reset, or allows generation if it has no confirmed exhaustion. A slow probe continues in the background. A successful refresh replaces the previous limits, so recovery can take effect before reset.

Quota errors from `agy` are returned as HTTP 429 with `retryable` set from Antigravity's own error report, so CLIProxyAPI can cool down and retry correctly. When `enforce_limits` rejects a request, the error also carries `retry_after_seconds` until the bucket resets, which CLIProxyAPI turns into a `Retry-After` header.

The plugin pauses the whole account only for a retryable invalid-license error and retires its idle ACP worker. Quota errors stay scoped to the affected model or the quota group reported by the usage cache, so another group with available quota remains usable.

ACP streams with tools buffer possible protocol markers even when retries are disabled. Mixed prose/tool classification is opt-in with `acp_recovery_timeout`: with recovery disabled (the default), prose that mentions tool markup and quoted or closed examples remain ordinary text. With a positive recovery timeout, a mixed prose/tool response, including repeated or adjacent wrappers, can only produce calls after a separate same-session confirmation matches the entire ordered batch. One missing invoke close between calls after a closed argument or shorthand opening tags with explicit declared parameter names and complete parameter closes can be used to construct a reference for confirmation. The reference itself is never executed. A confirmation may repeat the reference's shorthand parameter tags, but only if it reproduces every action, name and value exactly, with every invoke and wrapper close present. If a confirmation reply parses but changes a value, it is never executed; with stream recovery enabled, one same-session follow-up asks the model to reply only YES (confirm the exact original reference batch unchanged) or TEXT (decline). YES dispatches the original reference batch, not the altered reply. With stream recovery enabled, completed read events for the exact staged prompt path may precede mixed-batch confirmation. Unrelated, incomplete, unrecognized or conflicting tool activity and permission requests still block it. This exception does not allow full replay. When a reply's batch is malformed but the reply ends with a strictly valid, complete batch after it (a model correcting itself, for example after a nested `<invoke_calls>` wrapper), and no earlier batch parses on its own, that final batch is used as the reference for the same confirmation; the draft and any apology are dropped. Protocol examples inside Markdown inline or fenced code spans in the earlier prose do not count as an open parameter. With `acp_repair_parameter_tags` and stream recovery enabled, explicit element-style arguments in that final batch are normalized locally first, with values copied byte-for-byte, and the result still requires exact confirmation. No missing values are inferred. With `acp_repair_parameter_tags` and stream recovery enabled, explicit element-style arguments in a mixed batch can also form a reference for exact confirmation. For a rejected `<function_calls>` frame with tag-like content, stream recovery can request a fresh inspection even when the inner tag names or closing wrapper are malformed. A single leading `<function_calls>` frame with malformed invoke opening syntax (for example `<invoke_name="tool">`), no preceding prose and no simulated markers is instead treated as a failed leading call and sent through the normal leading repair path when recovery is enabled. Self-corrected trailing batches ignore protocol-looking text inside inline/fenced code spans and skip nested drafts inside a malformed outer wrapper; a standalone earlier parseable batch still blocks self-correction. A bare leading `<invoke ...>...</invoke>` block without the `<function_calls>` wrapper, including malformed `<invoke_name=...>` variants, is likewise repaired through the leading path instead of rejected or leaked as text; malformed invoke tags are held back from streaming while undecided. Inspection retries share the original session and deadline. A retry with progress text, a tool-call fence, missing required arguments or multiple distinct allowed inspections is discarded and may be retried. The plugin never picks a subset of a batch. The rejected frame itself is never sent for execution. Only a single strictly framed, declared `read_file`, `search_files`, `web_search`, `web_extract`, `skills_list`, `skill_view`, `find_path`, `grep`, `list_directory`, or `diagnostics` call may be forwarded for client authorization. Exact repeats from assistant history and simulated transcripts block this path; native activity blocks replay, confirmation and correction of the rejected batch, while one new read-only inspection remains eligible after native activity when the turn ends with `end_turn` and records no permission request or unsupported agent request. Without an inspection tool, a complete rejected wrapper may instead receive one non-interactive text handoff. The internal handoff requests a status and separate findings in the original language. Only findings are rendered, not separate requests for input. Unstructured replies or missing findings produce an explicit blocked status rather than an approval or completed action. Normal assistant questions and client permission decisions are unchanged. This costs an extra turn and cannot dispatch tools. A declined or unsafe answer still fails without sending partial actions. Explicit code examples remain text, and a closed example followed by ordinary prose or inline-code mentions stays text. A closed leading wrapper followed by protocol markup outside any wrapper (for example a stray bare `<invoke>` block) is a malformed tool call, not text: with recovery it enters the normal leading repair path, and otherwise it fails instead of streaming raw markup.

When a turn ends with a rejected client tool batch, the ACP session is kept instead of closed, so the client's next attempt does not replay the whole history into a new, uncached session. If nothing reached the client, an exact retry of the request continues it; if leading text was streamed, a follow-up that carries that text as the assistant turn (for example "Continue") continues it. If the client instead records the failure as its own assistant notice and then sends a new user message, the session continues from that notice. Each prompt starts with a note that no tool call from the failed reply was executed. A session is kept this way only once per lineage, so a second consecutive failure starts fresh, and a fresh session whose staged prompt was not fully read is closed as before.

When a leading client tool-call block is followed by a simulated bridge turn (for example, a `role=tool` transcript header inside `<USER_REQUEST>`), the plugin rejects the entire reply rather than treating the model’s claimed result as text or forwarding the original calls. ACP can request a clean replacement within `tool_call_repair_attempts`. When recovery is enabled, ACP streams keep `invalid_tool_call` internal and report a single `request_scoped` failure (422) if safe completion is impossible. With recovery disabled the original error is preserved. Ordinary examples followed by explanatory prose remain text.

Errors use the codes CLIProxyAPI's routing pipeline understands: malformed client payloads are `request_scoped` (HTTP 400, no credential cooldown), and models `agy` does not recognise are `model_not_found` (HTTP 404). Streaming failures are reported through `host.stream.close` with a structured `error_detail`, so they keep their HTTP status instead of collapsing into a generic 500.

### Multiple accounts

agy keeps its login, settings and conversations in `$HOME/.gemini/antigravity-cli`. To use several Antigravity accounts, give each its own home directory. The plugin runs `agy` with `HOME` (and `USERPROFILE` on Windows) set to the home of the account CLIProxyAPI selected.

#### Adding accounts from the CLIProxyAPI panel

The plugin adds an **Antigravity accounts** entry to the management panel's sidebar. It lists accounts a page at a time (filterable by email) and lets you add, disable and remove accounts. Usage limits load per account on demand (**Show limits**) instead of probing every account when the page opens:

1. Click **Add account**, then copy the Google sign-in URL (for example to open it in another browser profile) or click **Open Google sign-in**, and sign in with the account to add.
2. Google then shows an authorization code. Copy it and paste it into the panel.

An **Antigravity CLI** card also appears on the panel's OAuth login page. It runs the same flow, but the panel's callback box there expects the full `antigravity.google/oauth-callback` URL rather than just the code, so the sidebar page is the easier way.

Behind the scenes the plugin starts the official `agy` sign-in in a new home under `accounts_dir` (default `~/.agy-accounts`) and types the pasted code into it. The tokens are exchanged and stored by `agy` itself; the plugin never sees them. CLIProxyAPI then saves an auth file pointing at the new home. Adding accounts from the panel requires Linux or macOS.

The accounts page opens without a key prompt. A panel build with accounts-page session support can reuse the existing management-panel session even with **Remember password** off. Without that support, the accounts page requires a remembered login on the same origin; it accepts the current CPAMC `enc::v2::` storage format as well as the legacy format. Without an authenticated connection, the page shows the routing guide but does not load private account data or allow changes.

Use **Hide email addresses** before sharing your screen. The page shows numbered accounts and hides auth filenames and home paths, which can also contain email addresses. The preference is kept in your browser; it does not redact the management API or change how accounts are stored.

#### Adding accounts by hand

1. Sign in to each account in its own home:

   ```bash
   mkdir -p ~/.agy-accounts/work ~/.agy-accounts/personal
   HOME=~/.agy-accounts/work agy       # complete the login, then exit
   HOME=~/.agy-accounts/personal agy
   ```

2. Point the plugin at the directory:

   ```yaml
   plugins:
     configs:
       cliproxy-antigravity:
         accounts_dir: "~/.agy-accounts"
   ```

When the plugin is registered or reconfigured, it writes an `antigravity-<email>.json` auth file to CLIProxyAPI's `auth-dir` for every signed-in account that doesn't have one yet:

```json
{
  "type": "agy",
  "email": "work@example.com",
  "label": "work@example.com",
  "home": "/home/me/.agy-accounts/work",
  "disabled": false
}
```

You can also write these files yourself instead of using `accounts_dir`. An agy auth file without `home` uses the CLIProxyAPI process's own HOME. When `accounts_dir` is set, that default account gets an auth file only if it is signed in.

For requests without a native conversation ID, CLIProxyAPI chooses an eligible account using `routing.strategy`. `round-robin` (the default) rotates requests between eligible accounts of the same priority; `fill-first` prefers the first eligible account. On hosts that support `weighted-round-robin`, set that strategy and add a numeric `weight` to each auth file (for example, `3` and `1` for a roughly 75/25 request split). This divides requests, not tokens. Usage limits and quota cards are separate per account.

Things to know:

- New chats follow your routing strategy. [Native resumes](#conversation-resumption) stay with the original account unless your client explicitly replays the chat on another account.
- **Disable** keeps an auth record out of rotation without removing its sign-in, and retires its account-specific model registration. With no enabled `agy` auth records, no `agy` models are registered. Disable the plugin to stop serving `agy` requests entirely.
- **Remove** deletes the auth file but keeps the signed-in agy home. The plugin writes a `.cpa-auth-file-issued` marker inside each issued account home so `accounts_dir` will not recreate a panel-deleted auth file on restart or reload (remove the marker file if you want `accounts_dir` to re-import it).
- Model discovery (`agy models`) runs per enabled account home (`HOME`), outside the catalog lock.
- Each home has its own agy settings, MCP servers and plugins. The `workdir` is shared.

### Permission safety

`dangerously_skip_permissions` is deliberately **off by default**. When enabled, Antigravity can auto-approve tool calls including file writes and shell commands. Prefer Antigravity's scoped permission rules when possible.

Do not expose a CLIProxyAPI instance using this plugin to untrusted users unless you understand the consequences. A remote prompt may cause the `agy` process to operate on the configured `workdir` according to the permissions of the OS user running CLIProxyAPI and the permission policy configured in Antigravity.

## Compatibility and limitations

### Working directory

`workdir` is currently global for the plugin configuration. If one CLIProxyAPI instance serves several unrelated repositories, set `workdir` to a shared base path or configure per-instance plugins.

### Latency

Because each interaction invokes the official `agy` executable, response startup time is typically ~800ms–1.2s compared to ~150ms for raw persistent HTTP connections.

## Why this approach?

The project deliberately avoids turning an Antigravity account session into a reusable OAuth-backed HTTP provider. **Authentication, account sessions, model access, permissions, and communication with Antigravity remain managed by the official agy CLI.** The plugin executes the official `agy` executable, and `agy` handles authentication, sessions, and upstream service communication.

Google's public Antigravity CLI documentation describes headless mode as the programmatic interface for scripting, CI pipelines, machine-readable JSON/NDJSON output, model selection, permissions, and persistent stdin-driven sessions. This plugin builds on those documented interfaces rather than reverse-engineering the service or capturing session tokens.

## Development

```bash
gofmt -w *.go scripts/*.go
CGO_ENABLED=1 go test -v ./...
make smoke
```

No third-party Go dependencies are required for the plugin itself.

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) first. Security reports should follow [SECURITY.md](SECURITY.md).

## License

MIT. See [LICENSE](LICENSE).
