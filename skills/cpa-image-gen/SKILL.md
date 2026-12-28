---
name: cpa-image-gen
description: Use when asked to generate, create, illustrate, or edit raster images (PNG, JPG, avatars, icons, thumbnails, illustrations, mockups, UI assets, photos, or "buatin gambar") through the CLIProxyAPI (CPA) nano-banana endpoint instead of a local agy CLI. Covers image generation and reference-image editing via CPA's cliproxy-antigravity plugin.
---

# CLIProxyAPI Image Generation (`cpa-image-gen`)

Generate or edit raster images through a CLIProxyAPI server's built-in `nano-banana` model. CPA routes this to the `cliproxy-antigravity` plugin's `image-generator` subagent (Nano Banana).

## Quick Start

Set `CPA_API_BASE_URL` and `CPA_API_KEY` once in your shell, then run the bundled stdlib-only Python script:

```bash
export CPA_API_BASE_URL="https://your-cpa.example/v1"
export CPA_API_KEY="..."
python3 ~/.agents/skills/cpa-image-gen/scripts/generate.py \
  -o public/hero.png \
  -p "Clean editorial illustration of a developer workspace in morning light, minimal vector-inspired style, no text"
```

There is no baked-in CPA URL: pass `--base-url` or set `CPA_API_BASE_URL` explicitly to the trusted server, and use an API key issued for that server. The script prints only the verified absolute output path on stdout and exits non-zero on failure.

## Editing an Existing Image

Pass one or more local reference images with `-i` (repeatable, up to 4) and optionally a mask with `--mask`:

```bash
python3 ~/.agents/skills/cpa-image-gen/scripts/generate.py \
  -i path/to/source.jpg \
  -o path/to/edited.png \
  -p "Keep the subject identical. Change the background to a soft studio blue gradient."
```

## Options & Environment Variables

| Flag            | Env Var             | Default       | Purpose                                                                               |
| --------------- | ------------------- | ------------- | ------------------------------------------------------------------------------------- |
| `-o, --output`  | —                   | required      | Destination path (`.png`, `.jpg`, `.jpeg`)                                            |
| `-p, --prompt`  | —                   | required      | Generation or edit prompt                                                             |
| `-i, --input`   | —                   | none          | Reference image path (repeatable, max 4)                                              |
| `--mask`        | —                   | none          | Optional mask image for edits (use with at least one `-i`)                            |
| `-m, --model`   | `CPA_IMAGE_MODEL`   | `nano-banana` | CPA image model; must be exactly `nano-banana` (no `agy/` prefix)                     |
| `--size`        | `CPA_IMAGE_SIZE`    | none          | Optional size hint, e.g. `1024x1024`                                                  |
| `--base-url`    | `CPA_API_BASE_URL`  | required      | Trusted CPA API base URL (no default)                                                 |
| `--api-key`     | `CPA_API_KEY`       | required      | CPA API key (prefer `CPA_API_KEY`; `--api-key` can show up in `ps` and shell history) |
| `-t, --timeout` | `CPA_IMAGE_TIMEOUT` | `300`         | Request timeout in seconds                                                            |

## Requirements & Format Behavior

- **Required:** reachable CPA server with the `cliproxy-antigravity` plugin configured for `mode: acp` and `image_generation_enabled: true`; a valid CPA API key; Python 3.8+ (stdlib only, no pip packages).
- **Output formats:** `.png` maps to `output_format: "png"`; `.jpg` and `.jpeg` map to `output_format: "jpeg"`. `.webp` output is not supported by the plugin — use `.png` or `.jpg`.
- **Input formats:** PNG, JPEG, WebP, and GIF reference images (up to 4).
- **Response:** the plugin returns `b64_json` (`response_format: "url"` and streaming are not supported). The script decodes it and checks that its magic-byte signature matches the requested format (not a full image decode).
- **Cloudflare:** the script sends a non-default `User-Agent` so requests through the public CPA domain are not blocked with Cloudflare `1010`.
- **Redirects:** the script refuses redirects to another origin or scheme downgrade before the bearer token can be forwarded.
- **Runtime:** typically 20–45 seconds per image (up to `--timeout`).
- **Edits:** sent as `multipart/form-data` to `/v1/images/edits`; generation is sent as JSON to `/v1/images/generations`. A mask is passed as a best-effort hint to `image-generator`, not pixel-level inpainting.

## Output & Verification

- Use a workspace-relative path for project assets (e.g. `public/avatar.png`, `src/assets/banner.jpg`) or a temp path for throwaway previews.
- Report the exact absolute output path printed by the script.
- The script checks the decoded image's magic-byte signature and writes atomically; an empty result, wrong signature/format, or other validation failure exits non-zero without leaving a partial file. This is a signature check, not a full image decode.

## Troubleshooting

- `CPA_API_BASE_URL is required` / `must use http:// or https://`: set the trusted CPA base URL or pass `--base-url`.
- `CPA_API_KEY is required` / HTTP 401 or 403: export `CPA_API_KEY` (preferred over `--api-key`, which can appear in process listings and shell history).
- `only nano-banana is supported`: send `model: "nano-banana"` without an `agy/` or `antigravity/` prefix.
- HTTP 404 with `image generation is disabled`: enable `image_generation_enabled: true` and `mode: acp` in the plugin config on the server.
- HTTP 400: check the prompt, reference image format, or size of uploaded images.
- HTTP 429 / 502: upstream quota or capacity; retry or let CPA rotate to another account.
- Timeout on complex edits: retry with `-t 600`.
- Empty/invalid image response: simplify the prompt to 1–3 clear sentences and retry; check CPA `proxy-api` error logs on the server.

## When NOT to Use

- The user wants pure SVG/CSS/HTML code rather than a raster image.
- The target environment has no reachable CPA endpoint or API key; use the local `agy` CLI directly instead.
- You are already inside an agent with a native image-generation tool and the user requested that tool.
