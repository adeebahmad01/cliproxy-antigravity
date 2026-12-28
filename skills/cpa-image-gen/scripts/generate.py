#!/usr/bin/env python3
"""Generate or edit raster images through CLIProxyAPI's nano-banana endpoint."""

from __future__ import annotations

import argparse
import base64
import http.client
import json
import math
import os
import sys
import uuid
from pathlib import Path
from urllib import error, parse, request

ALLOWED_SCHEMES = ("http", "https")
DEFAULT_MODEL = "nano-banana"
DEFAULT_TIMEOUT = 300.0
USER_AGENT = "Mozilla/5.0 (compatible; cpa-image-gen/1.0)"

EXT_TO_FORMAT = {
    ".png": "png",
    ".jpg": "jpeg",
    ".jpeg": "jpeg",
}


def image_format(data: bytes) -> str | None:
    if data.startswith(b"\x89PNG\r\n\x1a\n"):
        return "png"
    if data.startswith(b"\xff\xd8\xff"):
        return "jpeg"
    if len(data) >= 12 and data[:4] == b"RIFF" and data[8:12] == b"WEBP":
        return "webp"
    if data.startswith((b"GIF87a", b"GIF89a")):
        return "gif"
    return None


def input_mime(data: bytes) -> str | None:
    fmt = image_format(data)
    return {
        "png": "image/png",
        "jpeg": "image/jpeg",
        "webp": "image/webp",
        "gif": "image/gif",
    }.get(fmt or "")


def normalize_base_url(raw: str) -> str:
    base = raw.strip().rstrip("/")
    for suffix in ("/images/generations", "/images/edits"):
        if base.lower().endswith(suffix):
            base = base[: -len(suffix)].rstrip("/")
            break
    return base


def read_image(path: Path, label: str) -> tuple[Path, bytes, str]:
    try:
        resolved = path.expanduser().resolve()
        if not resolved.is_file():
            raise RuntimeError(f"{label} image not found: {resolved}")
        data = resolved.read_bytes()
    except OSError as exc:
        raise RuntimeError(f"could not read {label} image {path}: {exc}") from exc
    if not data:
        raise RuntimeError(f"{label} image is empty: {resolved}")
    mime = input_mime(data)
    if not mime:
        raise RuntimeError(
            f"unsupported {label} image format (must be PNG, JPEG, WebP, or GIF): {resolved}"
        )
    return resolved, data, mime


def validate_api_key(raw: str) -> str:
    if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in raw):
        raise RuntimeError("CPA_API_KEY contains invalid control characters")
    api_key = raw.strip()
    if not api_key:
        raise RuntimeError(
            "CPA_API_KEY is required (set the environment variable or pass --api-key)"
        )
    return api_key


def build_multipart(
    fields: list[tuple[str, str]], files: list[tuple[str, Path, bytes, str]]
) -> tuple[bytes, str]:
    boundary = "----cpa-image-gen-" + uuid.uuid4().hex
    body = bytearray()
    for name, value in fields:
        body += f'--{boundary}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n'.encode(
            "utf-8"
        )
        body += value.encode("utf-8") + b"\r\n"
    for field, path, data, mime in files:
        filename = path.name.replace('"', "_").replace("\r", "_").replace("\n", "_")
        body += (
            f'--{boundary}\r\nContent-Disposition: form-data; name="{field}"; filename="{filename}"\r\n'
            f"Content-Type: {mime}\r\n\r\n"
        ).encode("utf-8")
        body += data + b"\r\n"
    body += f"--{boundary}--\r\n".encode("utf-8")
    return bytes(body), f"multipart/form-data; boundary={boundary}"


def error_message(raw: bytes) -> str:
    text = raw.decode("utf-8", errors="replace").strip()
    try:
        data = json.loads(text)
    except json.JSONDecodeError:
        data = None
    if isinstance(data, dict):
        err = data.get("error")
        if isinstance(err, dict):
            msg = err.get("message") or err.get("code") or err
            return str(msg)
        if err:
            return str(err)
        if data.get("message"):
            return str(data["message"])
    return text[:500] if text else "empty response"


class SameOriginRedirectHandler(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        try:
            old = parse.urlsplit(req.full_url)
            new = parse.urlsplit(newurl)
        except ValueError:
            return None
        if new.scheme not in ALLOWED_SCHEMES or (new.scheme, new.netloc) != (
            old.scheme,
            old.netloc,
        ):
            return None
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def post(
    url: str, body: bytes, content_type: str, api_key: str, timeout: float
) -> tuple[int, bytes]:
    try:
        parsed = parse.urlsplit(url)
    except ValueError as exc:
        raise RuntimeError(f"unsupported CPA base URL: {url!r}") from exc
    if parsed.scheme not in ALLOWED_SCHEMES or not parsed.netloc:
        raise RuntimeError(f"unsupported CPA base URL: {url!r}")
    try:
        req = request.Request(
            url,
            data=body,
            method="POST",
            headers={
                "Authorization": f"Bearer {api_key}",
                "Content-Type": content_type,
                "Accept": "application/json",
                "User-Agent": USER_AGENT,
            },
        )
        opener = request.build_opener(SameOriginRedirectHandler())
        with opener.open(req, timeout=timeout) as resp:
            return resp.status, resp.read()
    except error.HTTPError as exc:
        try:
            return exc.code, exc.read()
        except (OSError, http.client.HTTPException) as read_exc:
            raise RuntimeError(
                "request failed: could not read error response"
            ) from read_exc
    except ValueError as exc:
        raise RuntimeError("request failed: invalid API key or request header") from exc
    except OverflowError as exc:
        raise RuntimeError(f"request failed: {exc}") from exc
    except http.client.HTTPException as exc:
        raise RuntimeError(
            "request failed: incomplete or invalid HTTP response"
        ) from exc
    except (error.URLError, TimeoutError, OSError) as exc:
        reason = getattr(exc, "reason", None) or exc
        if isinstance(reason, http.client.HTTPException):
            raise RuntimeError(
                "request failed: incomplete or invalid HTTP response"
            ) from exc
        raise RuntimeError(f"request failed: {reason}") from exc


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Generate or edit raster images through CLIProxyAPI's nano-banana endpoint."
    )
    parser.add_argument(
        "-o", "--output", required=True, help="Destination path (.png, .jpg, or .jpeg)"
    )
    parser.add_argument(
        "-p", "--prompt", required=True, help="Image generation or edit prompt"
    )
    parser.add_argument(
        "-i",
        "--input",
        action="append",
        default=[],
        help="Reference image path (repeatable, max 4)",
    )
    parser.add_argument("--mask", help="Optional mask image path for edits")
    parser.add_argument(
        "-m",
        "--model",
        default=os.environ.get("CPA_IMAGE_MODEL", DEFAULT_MODEL),
        help="CPA image model (must be nano-banana; no agy/ prefix)",
    )
    parser.add_argument(
        "--size",
        default=os.environ.get("CPA_IMAGE_SIZE", ""),
        help="Optional size hint, e.g. 1024x1024",
    )
    parser.add_argument(
        "--base-url",
        default=os.environ.get("CPA_API_BASE_URL", ""),
        help="Trusted CPA API base URL (or set CPA_API_BASE_URL; required)",
    )
    parser.add_argument(
        "--api-key",
        default=os.environ.get("CPA_API_KEY", ""),
        help="CPA API key (prefer CPA_API_KEY; flags may appear in ps and shell history)",
    )
    parser.add_argument(
        "-t",
        "--timeout",
        type=float,
        default=None,
        help="Request timeout in seconds (default: 300; or set CPA_IMAGE_TIMEOUT)",
    )
    args = parser.parse_args()

    try:
        api_key = validate_api_key(args.api_key)
        raw_timeout = (
            args.timeout
            if args.timeout is not None
            else os.environ.get("CPA_IMAGE_TIMEOUT", str(DEFAULT_TIMEOUT))
        )
        try:
            timeout = float(raw_timeout)
        except (TypeError, ValueError) as exc:
            raise RuntimeError(f"invalid CPA_IMAGE_TIMEOUT: {raw_timeout!r}") from exc
        if not math.isfinite(timeout) or timeout <= 0:
            raise RuntimeError("timeout must be greater than 0")
        model = args.model.strip()
        if model.lower() != DEFAULT_MODEL:
            raise RuntimeError(
                f"only {DEFAULT_MODEL} is supported (do not add an agy/ or antigravity/ prefix); got {model!r}"
            )
        prompt = args.prompt.strip()
        if not prompt:
            raise RuntimeError("prompt is required")
        if len(args.input) > 4:
            raise RuntimeError("at most 4 reference images are supported")

        output_path = Path(args.output).expanduser().resolve()
        target_fmt = EXT_TO_FORMAT.get(output_path.suffix.lower())
        if not target_fmt:
            raise RuntimeError(
                "output must end in .png, .jpg, or .jpeg (.webp output is not supported)"
            )
        if args.mask and not args.input:
            raise RuntimeError("--mask requires at least one --input reference image")

        inputs = [read_image(Path(raw), "input") for raw in args.input]
        mask = read_image(Path(args.mask), "mask") if args.mask else None

        base_url = normalize_base_url(args.base_url)
        if not base_url:
            raise RuntimeError(
                "CPA_API_BASE_URL is required (set the environment variable or pass --base-url)"
            )
        try:
            parsed_base = parse.urlsplit(base_url)
        except ValueError as exc:
            raise RuntimeError("CPA_API_BASE_URL is invalid") from exc
        if parsed_base.scheme not in ALLOWED_SCHEMES:
            raise RuntimeError("CPA_API_BASE_URL must use http:// or https://")

        if inputs or mask:
            fields: list[tuple[str, str]] = [
                ("model", model),
                ("prompt", prompt),
                ("n", "1"),
                ("response_format", "b64_json"),
                ("output_format", target_fmt),
            ]
            if args.size.strip():
                fields.append(("size", args.size.strip()))
            files: list[tuple[str, Path, bytes, str]] = [
                ("image", path, data, mime) for path, data, mime in inputs
            ]
            if mask:
                files.append(("mask", mask[0], mask[1], mask[2]))
            body, content_type = build_multipart(fields, files)
            endpoint = f"{base_url}/images/edits"
        else:
            payload: dict[str, object] = {
                "model": model,
                "prompt": prompt,
                "n": 1,
                "response_format": "b64_json",
                "output_format": target_fmt,
            }
            if args.size.strip():
                payload["size"] = args.size.strip()
            body = json.dumps(payload).encode("utf-8")
            content_type = "application/json"
            endpoint = f"{base_url}/images/generations"

        status, raw = post(endpoint, body, content_type, api_key, timeout)
        if status < 200 or status >= 300:
            raise RuntimeError(
                f"CPA image request failed (HTTP {status}): {error_message(raw)}"
            )

        try:
            response = json.loads(raw.decode("utf-8"))
        except (json.JSONDecodeError, UnicodeDecodeError) as exc:
            raise RuntimeError(f"CPA returned invalid JSON: {exc}") from exc
        if not isinstance(response, dict):
            raise RuntimeError("CPA returned an unexpected response")
        if response.get("error"):
            raise RuntimeError(f"CPA image request failed: {error_message(raw)}")
        items = response.get("data")
        if not isinstance(items, list) or not items or not isinstance(items[0], dict):
            raise RuntimeError("CPA response did not contain data[0]")
        b64 = items[0].get("b64_json")
        if not isinstance(b64, str) or not b64.strip():
            raise RuntimeError("CPA response did not contain data[0].b64_json")
        try:
            image_bytes = base64.b64decode(b64)
        except Exception as exc:
            raise RuntimeError(f"could not decode b64_json: {exc}") from exc
        if not image_bytes:
            raise RuntimeError("CPA returned empty image data")
        if image_bytes.startswith(b"\x89PNG\r\n\x1a\n"):
            actual_fmt = "png"
        elif image_bytes.startswith(b"\xff\xd8\xff"):
            actual_fmt = "jpeg"
        else:
            actual_fmt = image_format(image_bytes)
        if actual_fmt != target_fmt:
            raise RuntimeError(
                f"CPA returned {actual_fmt or 'unknown'} image data, expected {target_fmt}"
            )

        output_path.parent.mkdir(parents=True, exist_ok=True)
        tmp_path = output_path.with_name(output_path.name + f".tmp-{uuid.uuid4().hex}")
        try:
            tmp_path.write_bytes(image_bytes)
            os.replace(tmp_path, output_path)
        finally:
            if tmp_path.exists():
                try:
                    tmp_path.unlink()
                except OSError:
                    pass
        if not output_path.is_file() or output_path.stat().st_size == 0:
            raise RuntimeError(f"final output file is missing or empty: {output_path}")
    except (RuntimeError, OSError) as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 1

    print(output_path)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
