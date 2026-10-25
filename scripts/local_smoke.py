#!/usr/bin/env python3
"""Run a bounded local smoke test against synthetic Account, BI, and ML APIs.

The script builds and launches the real API-Gateway and Insight-Service binaries.
It binds only to 127.0.0.1 and does not contact Keycloak, production services, or
external model providers. No request bodies, tokens, or fixture contents are
printed. Runtime settings are supplied through SMOKE_DATABASE_URL, LISTEN_ADDR,
ACCOUNT_URL, BUSINESS_IMPACT_URL, INSIGHT_URL, BI_URL, and ML_URL. Offline builds
use the pre-populated Go module cache selected by SMOKE_GOMODCACHE.
"""

from __future__ import annotations

import base64
import http.client
import ipaddress
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, quote, unquote, urlencode, urlsplit


GATEWAY_DIR = Path(__file__).resolve().parents[1]
REPOS_DIR = GATEWAY_DIR.parent
INSIGHT_DIR = REPOS_DIR / "Insight-Service"

COMPANY_ID = "00000000-0000-4000-8000-000000000001"
USER_ID = "00000000-0000-4000-8000-000000000002"
EVENT_ID = "00000000-0000-4000-8000-000000000003"
CONTEXT_VERSION = "sha256:" + "a" * 64
COMPANY_EXTERNAL_ID = "U_100"
CARD_ID = "opaque:card-1"
TRUSTED_ROLE = "генеральный директор"
CHAT_MESSAGE = "Explain the synthetic card without adding outside context."
SNAPSHOT_MARKER = "synthetic-snapshot-marker-not-for-ml"

CHAT_IDEMPOTENCY_KEY = str(uuid.uuid4())
REANALYZE_IDEMPOTENCY_KEY = str(uuid.uuid4())
REANALYZE_NEW_KEY = str(uuid.uuid4())

AUTHORIZED_TOKEN = "e30." + base64.urlsafe_b64encode(
    json.dumps({"sub": USER_ID}, separators=(",", ":")).encode("utf-8")
).decode("ascii").rstrip("=") + ".synthetic-signature"
DENIED_TOKEN = "e30." + base64.urlsafe_b64encode(
    json.dumps({"sub": "00000000-0000-4000-8000-000000000007"}, separators=(",", ":")).encode("utf-8")
).decode("ascii").rstrip("=") + ".synthetic-signature"
AUTHORIZED_HEADER = "Bearer " + AUTHORIZED_TOKEN
DENIED_HEADER = "Bearer " + DENIED_TOKEN

MAX_REQUEST_BYTES = 64 * 1024
MAX_RESPONSE_BYTES = 2 * 1024 * 1024
MAX_CHUNK_LINE_BYTES = 4096
MAX_TRAILER_BYTES = 8192
MAX_TRAILER_FIELDS = 32
PROCESS_START_TIMEOUT = 8.0
HTTP_TIMEOUT = 5.0


class SmokeFailure(Exception):
    """A safe, bounded smoke failure with no request or response contents."""


class SharedState:
    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.counts: dict[str, int] = {}
        self.events: list[str] = []
        self.flags: dict[str, bool] = {}
        self.violations: list[str] = []
        self.ml_card_version = 7
        self.rebuild_count = 0

    def record(self, event: str) -> None:
        with self._lock:
            self.events.append(event)
            self.counts[event] = self.counts.get(event, 0) + 1

    def set_flag(self, name: str, value: bool) -> None:
        with self._lock:
            self.flags[name] = value

    def flag(self, name: str) -> bool:
        with self._lock:
            return self.flags.get(name, False)

    def add_violation(self, name: str) -> None:
        with self._lock:
            self.violations.append(name)

    def clear_events(self) -> None:
        with self._lock:
            self.events.clear()

    def event_snapshot(self) -> list[str]:
        with self._lock:
            return list(self.events)

    def count(self, event: str) -> int:
        with self._lock:
            return self.counts.get(event, 0)

    def ml_work_count(self) -> int:
        with self._lock:
            return sum(
                self.counts.get(event, 0)
                for event in ("ml.context", "ml.card", "ml.chat", "ml.rebuild")
            )

    def version(self) -> int:
        with self._lock:
            return self.ml_card_version

    def rebuilds(self) -> int:
        with self._lock:
            return self.rebuild_count

    def increment_card_version(self) -> int:
        with self._lock:
            self.ml_card_version += 1
            self.rebuild_count += 1
            return self.ml_card_version

    def clean_headers(self) -> bool:
        with self._lock:
            return not self.violations


class QuietHTTPServer(ThreadingHTTPServer):
    daemon_threads = True
    block_on_close = False

    def handle_error(self, request: object, client_address: object) -> None:
        del request, client_address


class ManagedServer:
    def __init__(self, server: QuietHTTPServer) -> None:
        self.server = server
        self.thread = threading.Thread(target=server.serve_forever, daemon=True)
        self._closed = False
        self._lock = threading.Lock()
        self.thread.start()

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self.server.server_address[1]}"

    def close(self) -> None:
        with self._lock:
            if self._closed:
                return
            self._closed = True
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)


class LocalResponse:
    def __init__(self, status: int, headers: dict[str, str], body: bytes) -> None:
        self.status = status
        self.headers = headers
        self.body = body


def require(condition: bool, label: str) -> None:
    if not condition:
        raise SmokeFailure(label)


def require_status(response: LocalResponse, expected: int, label: str) -> None:
    if response.status != expected:
        error_code = ""
        try:
            payload = json.loads(response.body)
            error = payload.get("error") if isinstance(payload, dict) else None
            code = error.get("code") if isinstance(error, dict) else None
            if isinstance(code, str) and code.isascii() and code.replace("_", "").isalnum():
                error_code = f" (error.code={code})"
        except (json.JSONDecodeError, UnicodeDecodeError):
            pass
        raise SmokeFailure(f"{label}: expected HTTP {expected}, got {response.status}{error_code}")


def response_json(response: LocalResponse, label: str) -> dict[str, object]:
    try:
        value = json.loads(response.body)
    except (json.JSONDecodeError, UnicodeDecodeError):
        raise SmokeFailure(f"{label}: invalid JSON response") from None
    if not isinstance(value, dict):
        raise SmokeFailure(f"{label}: expected a JSON object")
    return value


def send_json(handler: BaseHTTPRequestHandler, status: int, value: object) -> None:
    body = json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    handler.send_response(status)
    handler.send_header("Content-Type", "application/json")
    handler.send_header("Cache-Control", "no-store")
    handler.send_header("Content-Length", str(len(body)))
    handler.end_headers()
    if handler.command != "HEAD":
        handler.wfile.write(body)


def empty_response(handler: BaseHTTPRequestHandler, status: int) -> None:
    handler.send_response(status)
    handler.send_header("Content-Length", "0")
    handler.end_headers()


def is_http_token_byte(value: int) -> bool:
    return (
        48 <= value <= 57
        or 65 <= value <= 90
        or 97 <= value <= 122
        or value in b"!#$%&'*+-.^_`|~"
    )


def valid_chunk_extensions(value: bytes) -> bool:
    """Validate and ignore RFC-style chunk extensions after the chunk size."""
    index = 0
    while index < len(value):
        while index < len(value) and value[index] in (32, 9):
            index += 1
        if index == len(value):
            return True
        if value[index] != 59:  # ;
            return False
        index += 1
        while index < len(value) and value[index] in (32, 9):
            index += 1

        name_start = index
        while index < len(value) and is_http_token_byte(value[index]):
            index += 1
        if index == name_start:
            return False
        while index < len(value) and value[index] in (32, 9):
            index += 1

        if index < len(value) and value[index] == 61:  # =
            index += 1
            while index < len(value) and value[index] in (32, 9):
                index += 1
            if index == len(value):
                return False
            if value[index] == 34:  # quoted-string
                index += 1
                closed = False
                while index < len(value):
                    char = value[index]
                    index += 1
                    if char == 34:
                        closed = True
                        break
                    if char == 92:  # quoted-pair
                        if index == len(value):
                            return False
                        escaped = value[index]
                        index += 1
                        if escaped not in (9, 32) and not 33 <= escaped <= 126 and escaped < 128:
                            return False
                        continue
                    valid_qdtext = (
                        char in (9, 32, 33)
                        or 35 <= char <= 91
                        or 93 <= char <= 126
                        or char >= 128
                    )
                    if not valid_qdtext:
                        return False
                if not closed:
                    return False
            else:
                value_start = index
                while index < len(value) and is_http_token_byte(value[index]):
                    index += 1
                if index == value_start:
                    return False
            while index < len(value) and value[index] in (32, 9):
                index += 1

        if index < len(value) and value[index] != 59:
            return False
    return True


def parse_chunk_size(line: bytes) -> int | None:
    if len(line) > MAX_CHUNK_LINE_BYTES or not line.endswith(b"\r\n"):
        return None
    value = line[:-2]
    size_text, separator, extensions = value.partition(b";")
    if separator:
        size_text = size_text.rstrip(b" \t")
    if not size_text or any(char not in b"0123456789abcdefABCDEF" for char in size_text):
        return None
    if separator and not valid_chunk_extensions(b";" + extensions):
        return None
    try:
        return int(size_text, 16)
    except ValueError:
        return None


def read_chunked_body(handler: BaseHTTPRequestHandler) -> bytes | None:
    body = bytearray()
    while True:
        line = handler.rfile.readline(MAX_CHUNK_LINE_BYTES + 1)
        size = parse_chunk_size(line)
        if size is None or size > MAX_REQUEST_BYTES - len(body):
            return None
        if size == 0:
            trailer_bytes = 0
            trailer_fields = 0
            while True:
                trailer = handler.rfile.readline(MAX_CHUNK_LINE_BYTES + 1)
                trailer_bytes += len(trailer)
                if (
                    len(trailer) > MAX_CHUNK_LINE_BYTES
                    or trailer_bytes > MAX_TRAILER_BYTES
                    or not trailer.endswith(b"\r\n")
                ):
                    return None
                if trailer == b"\r\n":
                    return bytes(body)
                field = trailer[:-2]
                name, separator, value = field.partition(b":")
                if (
                    not separator
                    or not name
                    or any(not is_http_token_byte(char) for char in name)
                    or any(char < 32 and char != 9 or char == 127 for char in value)
                ):
                    return None
                trailer_fields += 1
                if trailer_fields > MAX_TRAILER_FIELDS:
                    return None
        chunk = handler.rfile.read(size)
        if len(chunk) != size or handler.rfile.read(2) != b"\r\n":
            return None
        body.extend(chunk)


def read_request_body(handler: BaseHTTPRequestHandler) -> bytes | None:
    content_lengths = handler.headers.get_all("Content-Length", [])
    transfer_encodings = handler.headers.get_all("Transfer-Encoding", [])
    if len(content_lengths) > 1 or len(transfer_encodings) > 1 or (content_lengths and transfer_encodings):
        return None
    if transfer_encodings:
        if transfer_encodings[0].strip().lower() != "chunked":
            return None
        return read_chunked_body(handler)

    raw_length = content_lengths[0].strip() if content_lengths else "0"
    if not raw_length.isascii() or not raw_length.isdecimal():
        return None
    length_text = raw_length.lstrip("0") or "0"
    if len(length_text) > len(str(MAX_REQUEST_BYTES)):
        return None
    length = int(length_text)
    if length > MAX_REQUEST_BYTES:
        return None
    raw = handler.rfile.read(length) if length else b""
    if len(raw) != length:
        return None
    return raw


def read_json_request(handler: BaseHTTPRequestHandler) -> tuple[dict[str, object] | None, bytes]:
    raw = read_request_body(handler)
    if raw is None:
        return None, b""
    try:
        value = json.loads(raw)
    except (json.JSONDecodeError, UnicodeDecodeError):
        return None, raw
    if not isinstance(value, dict):
        return None, raw
    return value, raw


def identity_headers_clean(headers: object) -> bool:
    return all(
        headers.get(name) is None
        for name in ("X-Service-Key", "X-User-ID", "X-Role")
    )


def mark_identity_headers(state: SharedState, service: str, headers: object) -> None:
    if not identity_headers_clean(headers):
        state.add_violation(service)


def make_feed() -> dict[str, object]:
    return {
        "company_id": COMPANY_ID,
        "role": TRUSTED_ROLE,
        "period": "7d",
        "analysis": {
            "request_id": "00000000-0000-4000-8000-000000000008",
            "requested_by": USER_ID,
            "context_version": CONTEXT_VERSION,
            "status": "synced",
        },
        "company": {"id": COMPANY_ID, "external_id": COMPANY_EXTERNAL_ID},
        "items": [],
        "total": 0,
        "page": 1,
        "page_size": 1,
    }


def make_bi_card() -> dict[str, object]:
    return {
        "schema_version": "1.0",
        "card_id": CARD_ID,
        "revision": 3,
        "news_id": EVENT_ID,
        "news_revision": 1,
        "company_id": COMPANY_ID,
        "company_external_id": COMPANY_EXTERNAL_ID,
        "context_version": CONTEXT_VERSION,
        "status": "ready",
        "level": "medium",
        "score": 0.5,
        "what_happened": {"text": "synthetic event"},
        "why_important": {"text": "synthetic impact"},
        "consequences": [],
        "actions": [],
        "bank_view": {},
        "hypotheses": [],
        "channels": [],
        "factors": [],
        "sources": [],
        "disclaimer": "synthetic test data",
        "trace": {},
        "created_at": "2026-10-25T00:00:00Z",
        "validation_warnings": [],
        "ml_card": {
            "card_id": CARD_ID,
            "company_id": COMPANY_ID,
            "version": 7,
            "context_version": CONTEXT_VERSION,
            "event_id": EVENT_ID,
        },
    }


def make_ml_card(version: int) -> dict[str, object]:
    return {
        "card_id": CARD_ID,
        "company_id": COMPANY_ID,
        "version": version,
        "context_version": CONTEXT_VERSION,
        "event_id": EVENT_ID,
    }


def make_account_handler(state: SharedState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt: str, *args: object) -> None:
            del fmt, args

        def do_GET(self) -> None:
            mark_identity_headers(state, "account", self.headers)
            state.record("account." + self.path)
            if self.path == "/api/account-service/health":
                state.set_flag("account_prefix_preserved", True)
                send_json(self, 200, {"status": "synthetic"})
            elif self.path == "/api/account-service/ready":
                send_json(self, 200, {"status": "ready"})
            else:
                send_json(self, 404, {"error": "not_found"})

    return Handler


def make_bi_handler(state: SharedState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt: str, *args: object) -> None:
            del fmt, args

        def _authorize(self) -> bool:
            mark_identity_headers(state, "bi", self.headers)
            authorization = self.headers.get("Authorization", "")
            if authorization == DENIED_HEADER:
                state.record("bi.denied")
                send_json(self, 403, {"error": "forbidden"})
                return False
            if authorization != AUTHORIZED_HEADER:
                state.record("bi.unauthorized")
                send_json(self, 401, {"error": "unauthorized"})
                return False
            state.set_flag("bi_bearer_forwarded", True)
            return True

        def do_GET(self) -> None:
            parsed = urlsplit(self.path)
            path = unquote(parsed.path)
            if path == "/ready":
                state.record("bi.ready")
                send_json(self, 200, {"status": "ready"})
                return
            if not self._authorize():
                return
            query = parse_qs(parsed.query, keep_blank_values=True, strict_parsing=False)
            if path == "/v1/feed":
                state.record("bi.feed")
                allowed = {"company_id", "page_size"}
                if set(query) - allowed or query.get("company_id") != [COMPANY_ID]:
                    send_json(self, 400, {"error": "invalid_query"})
                    return
                if "page_size" in query and query["page_size"] != ["1"]:
                    send_json(self, 400, {"error": "invalid_query"})
                    return
                state.set_flag("bi_prefix_stripped", True)
                send_json(self, 200, make_feed())
                return
            if path == f"/v1/cards/{CARD_ID}":
                state.record("bi.card")
                revision = query.get("revision", [])
                if revision not in ([], ["3"]):
                    send_json(self, 409, {"error": "stale_revision"})
                    return
                send_json(self, 200, make_bi_card())
                return
            expected_snapshot = f"/v1/companies/{COMPANY_ID}/contexts/{CONTEXT_VERSION}"
            if path == expected_snapshot:
                state.record("bi.snapshot")
                send_json(
                    self,
                    200,
                    {
                        "company": {"id": COMPANY_ID, "external_id": COMPANY_EXTERNAL_ID},
                        "context_version": CONTEXT_VERSION,
                        "synthetic_marker": SNAPSHOT_MARKER,
                    },
                )
                return
            state.record("bi.unexpected")
            send_json(self, 404, {"error": "not_found"})

    return Handler


def make_ml_handler(state: SharedState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt: str, *args: object) -> None:
            del fmt, args

        def do_GET(self) -> None:
            mark_identity_headers(state, "ml", self.headers)
            if self.headers.get("Authorization") is not None:
                state.add_violation("ml.authorization")
            parsed = urlsplit(self.path)
            path = unquote(parsed.path)
            if path == "/health":
                state.record("ml.health")
                send_json(self, 200, {"status": "ok"})
                return
            if path == f"/v1/companies/{COMPANY_ID}/context":
                state.record("ml.context")
                send_json(
                    self,
                    200,
                    {
                        "origin": "account",
                        "context_version": CONTEXT_VERSION,
                        "raw": {"external_id": COMPANY_EXTERNAL_ID},
                        "overrides": [],
                    },
                )
                return
            prefix = "/v1/cards/"
            if path.startswith(prefix) and "/" not in path[len(prefix):]:
                card_id = path[len(prefix):]
                if card_id != CARD_ID:
                    send_json(self, 404, {"error": "not_found"})
                    return
                state.record("ml.card")
                send_json(self, 200, make_ml_card(state.version()))
                return
            state.record("ml.unexpected")
            send_json(self, 404, {"error": "not_found"})

        def do_POST(self) -> None:
            mark_identity_headers(state, "ml", self.headers)
            if self.headers.get("Authorization") is not None:
                state.add_violation("ml.authorization")
            value, raw = read_json_request(self)
            if value is None:
                send_json(self, 400, {"error": "invalid_json"})
                return
            parsed = urlsplit(self.path)
            path = unquote(parsed.path)
            if path == "/v1/chat":
                state.record("ml.chat")
                exact_fields = {"companyId", "userId", "role", "message", "contextCardId"}
                state.set_flag(
                    "ml_chat_identity_valid",
                    value.get("companyId") == COMPANY_ID
                    and value.get("userId") == USER_ID
                    and value.get("role") == TRUSTED_ROLE
                    and value.get("contextCardId") == CARD_ID
                    and set(value) == exact_fields,
                )
                state.set_flag("ml_chat_message_exact", value.get("message") == CHAT_MESSAGE)
                state.set_flag(
                    "ml_chat_conversation_state_not_forwarded",
                    not any(key.lower() in {"history", "conversation_id", "conversationid"} for key in value),
                )
                state.set_flag("ml_chat_snapshot_not_forwarded", SNAPSHOT_MARKER.encode("utf-8") not in raw)
                send_json(
                    self,
                    200,
                    {
                        "replyId": "synthetic-reply",
                        "createdAt": "2026-10-25T00:00:00Z",
                        "content": "synthetic response",
                        "citations": [{"source": "synthetic"}],
                        "trace": {"status": "completed"},
                    },
                )
                return
            prefix = "/v1/cards/"
            suffix = "/rebuild"
            if path.startswith(prefix) and path.endswith(suffix):
                card_id = path[len(prefix):-len(suffix)]
                if card_id != CARD_ID or set(value) != {"instruction"}:
                    send_json(self, 404, {"error": "not_found"})
                    return
                state.record("ml.rebuild")
                version = state.increment_card_version()
                send_json(self, 200, make_ml_card(version))
                return
            state.record("ml.unexpected")
            send_json(self, 404, {"error": "not_found"})

    return Handler


def start_server(handler: type[BaseHTTPRequestHandler]) -> ManagedServer:
    try:
        return ManagedServer(QuietHTTPServer(("127.0.0.1", 0), handler))
    except OSError:
        raise SmokeFailure("could not bind a synthetic localhost server") from None


def reserve_port() -> int:
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.bind(("127.0.0.1", 0))
            return int(sock.getsockname()[1])
    except OSError:
        raise SmokeFailure("could not reserve a localhost port") from None


def local_request(
    base_url: str,
    path: str,
    method: str = "GET",
    body: bytes | None = None,
    headers: dict[str, str] | None = None,
    timeout: float = HTTP_TIMEOUT,
) -> LocalResponse:
    parsed = urlsplit(base_url)
    if parsed.hostname != "127.0.0.1" or parsed.port is None:
        raise SmokeFailure("smoke attempted to use a non-local service address")
    connection = http.client.HTTPConnection(parsed.hostname, parsed.port, timeout=timeout)
    try:
        connection.request(method, path, body=body, headers=headers or {})
        response = connection.getresponse()
        response_body = response.read(MAX_RESPONSE_BYTES + 1)
        if len(response_body) > MAX_RESPONSE_BYTES:
            raise SmokeFailure("local service response exceeded the smoke size limit")
        response_headers = {name.lower(): value for name, value in response.getheaders()}
        return LocalResponse(response.status, response_headers, response_body)
    except SmokeFailure:
        raise
    except Exception as exc:
        raise SmokeFailure(f"local {method} request failed ({type(exc).__name__})") from None
    finally:
        connection.close()


def runtime_env(tmp: Path, extra: dict[str, str]) -> dict[str, str]:
    return {
        "PATH": os.environ.get("PATH", ""),
        "HOME": str(tmp),
        "TMPDIR": str(tmp),
        **extra,
    }


def isolated_smoke_database_url() -> str:
    database_url = os.environ.get("SMOKE_DATABASE_URL", "")
    if not database_url:
        raise SmokeFailure(
            "SMOKE_DATABASE_URL is required and must point to an isolated disposable local PostgreSQL test database"
        )
    try:
        parsed = urlsplit(database_url)
        hostname = parsed.hostname
        _ = parsed.port
        address = ipaddress.ip_address(hostname) if hostname and hostname != "localhost" else None
    except ValueError:
        raise SmokeFailure(
            "SMOKE_DATABASE_URL must be a valid PostgreSQL URL using a loopback host for an isolated test database"
        ) from None
    is_loopback = hostname == "localhost" or (address is not None and address.is_loopback)
    if parsed.scheme.lower() not in {"postgres", "postgresql"} or not is_loopback or not parsed.path.strip("/"):
        raise SmokeFailure(
            "SMOKE_DATABASE_URL must use postgres:// or postgresql://, a loopback host, and a database name"
        )
    return database_url


def isolated_go_module_cache() -> Path:
    module_cache = os.environ.get("SMOKE_GOMODCACHE", "")
    if not module_cache:
        raise SmokeFailure(
            "SMOKE_GOMODCACHE is required and must point to a pre-populated Go module cache; smoke builds offline and does not download modules"
        )
    try:
        resolved = Path(module_cache).expanduser().resolve(strict=True)
    except OSError:
        raise SmokeFailure("SMOKE_GOMODCACHE must point to an existing pre-populated Go module cache directory") from None
    if not resolved.is_dir():
        raise SmokeFailure("SMOKE_GOMODCACHE must point to an existing pre-populated Go module cache directory")
    return resolved


def build_env(tmp: Path, modules: Path) -> dict[str, str]:
    cache = tmp / "go-cache"
    cache.mkdir(exist_ok=True)
    return runtime_env(
        tmp,
        {
            "GOCACHE": str(cache),
            "GOMODCACHE": str(modules),
            "GOTOOLCHAIN": "local",
            "GOPROXY": "off",
            "GOSUMDB": "off",
            "GOFLAGS": "-buildvcs=false",
            "CGO_ENABLED": "0",
        },
    )


def build_binary(
    repo: Path,
    package: str,
    output: Path,
    env: dict[str, str],
    label: str,
    timeout: float,
) -> None:
    if not repo.is_dir():
        raise SmokeFailure(f"{label} checkout is missing")
    if shutil.which("go", path=env.get("PATH")) is None:
        raise SmokeFailure("Go toolchain is unavailable")
    try:
        result = subprocess.run(
            ["go", "build", "-buildvcs=false", "-o", str(output), package],
            cwd=repo,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=timeout,
            check=False,
        )
    except subprocess.TimeoutExpired:
        raise SmokeFailure(f"{label} build timed out") from None
    except OSError as exc:
        raise SmokeFailure(f"{label} build could not start ({type(exc).__name__})") from None
    if result.returncode != 0 or not output.is_file():
        if label == "Insight":
            raise SmokeFailure("Insight build failed; verify the offline module cache and Insight source tree")
        raise SmokeFailure(f"{label} build failed")


def stop_process(process: subprocess.Popen[bytes] | None) -> None:
    if process is None or process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=4)
    except subprocess.TimeoutExpired:
        process.kill()
        try:
            process.wait(timeout=2)
        except subprocess.TimeoutExpired:
            pass


def start_process(
    binary: Path,
    env: dict[str, str],
    probe_path: str,
    label: str,
    processes: list[subprocess.Popen[bytes]],
    listen_address: str | None = None,
) -> tuple[subprocess.Popen[bytes], str]:
    attempts = 1 if listen_address is not None else 3
    for _ in range(attempts):
        address = listen_address or f"127.0.0.1:{reserve_port()}"
        if not address.startswith("127.0.0.1:"):
            raise SmokeFailure(f"{label} restart address was not loopback")
        service_url = f"http://{address}"
        process_env = dict(env)
        process_env["LISTEN_ADDR"] = address
        try:
            process = subprocess.Popen(
                [str(binary)],
                cwd=binary.parent,
                env=process_env,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
        except OSError as exc:
            raise SmokeFailure(f"{label} process could not start ({type(exc).__name__})") from None
        processes.append(process)
        deadline = time.monotonic() + PROCESS_START_TIMEOUT
        while time.monotonic() < deadline:
            if process.poll() is not None:
                stop_process(process)
                raise SmokeFailure(f"{label} process exited during startup")
            try:
                response = local_request(service_url, probe_path, timeout=0.4)
                if response.status == 200:
                    return process, service_url
            except SmokeFailure:
                pass
            time.sleep(0.05)
        stop_process(process)
    raise SmokeFailure(f"{label} failed to bind a localhost port")


def start_gateway_and_insight(
    tmp: Path,
    account: ManagedServer,
    bi: ManagedServer,
    ml: ManagedServer,
    database_url: str,
    module_cache: Path,
    processes: list[subprocess.Popen[bytes]],
) -> tuple[str, str, subprocess.Popen[bytes], Path, dict[str, str]]:
    runtime_home = tmp / "runtime-home"
    runtime_home.mkdir(exist_ok=True)
    insight_env = runtime_env(
        runtime_home,
        {
            "BI_URL": bi.url,
            "ML_URL": ml.url,
            "DATABASE_URL": database_url,
            "HTTP_TIMEOUT": "3s",
            "ML_TIMEOUT": "3s",
            "MAX_JSON_BYTES": str(MAX_RESPONSE_BYTES),
        },
    )
    insight_binary = tmp / "insight"
    gateway_binary = tmp / "gateway"
    cache_env = build_env(tmp, module_cache)
    build_binary(INSIGHT_DIR, "./cmd/insight", insight_binary, cache_env, "Insight", 60.0)
    print("PASS build Insight")
    build_binary(GATEWAY_DIR, ".", gateway_binary, cache_env, "Gateway", 60.0)
    print("PASS build Gateway")

    insight_process, insight_url = start_process(
        insight_binary, insight_env, "/readyz", "Insight", processes
    )
    insight_env["LISTEN_ADDR"] = f"127.0.0.1:{urlsplit(insight_url).port}"
    gateway_env = runtime_env(
        runtime_home,
        {
            "ACCOUNT_URL": account.url,
            "BUSINESS_IMPACT_URL": bi.url,
            "INSIGHT_URL": insight_url,
            "CORS_ORIGINS": "http://localhost:5173",
            "CONNECT_TIMEOUT": "1s",
            "ACCOUNT_TIMEOUT": "3s",
            "BUSINESS_IMPACT_TIMEOUT": "3s",
            "INSIGHT_TIMEOUT": "12s",
        },
    )
    gateway_process, gateway_url = start_process(
        gateway_binary, gateway_env, "/healthz", "Gateway", processes
    )
    del gateway_process
    return gateway_url, insight_url, insight_process, insight_binary, insight_env


def chat_body() -> bytes:
    return json.dumps(
        {
            "company_id": COMPANY_ID,
            "message": CHAT_MESSAGE,
            "card_id": CARD_ID,
            "revision": 3,
        },
        separators=(",", ":"),
    ).encode("utf-8")


def post_gateway(
    gateway_url: str,
    path: str,
    body: bytes,
    key: str | None,
    authorization: str | None = AUTHORIZED_HEADER,
    spoof_headers: bool = False,
) -> LocalResponse:
    headers = {"Content-Type": "application/json"}
    if authorization is not None:
        headers["Authorization"] = authorization
    if key is not None:
        headers["Idempotency-Key"] = key
    if spoof_headers:
        headers.update(
            {
                "X-Service-Key": "synthetic-browser-key",
                "X-User-ID": "00000000-0000-4000-8000-000000000099",
                "X-Role": "spoofed-role",
            }
        )
    return local_request(gateway_url, path, method="POST", body=body, headers=headers)


def run_smoke(tmp: Path, database_url: str, module_cache: Path) -> None:
    state = SharedState()
    servers: list[ManagedServer] = []
    processes: list[subprocess.Popen[bytes]] = []
    try:
        account = start_server(make_account_handler(state))
        servers.append(account)
        bi = start_server(make_bi_handler(state))
        servers.append(bi)
        ml = start_server(make_ml_handler(state))
        servers.append(ml)

        gateway_url, insight_url, insight_process, insight_binary, insight_env = start_gateway_and_insight(
            tmp, account, bi, ml, database_url, module_cache, processes
        )

        account_response = local_request(
            gateway_url,
            "/api/account-service/health",
            headers={
                "X-Service-Key": "synthetic-browser-key",
                "X-User-ID": "00000000-0000-4000-8000-000000000099",
                "X-Role": "spoofed-role",
            },
        )
        require_status(account_response, 200, "Account route")
        require(state.flag("account_prefix_preserved"), "Account prefix was not preserved")

        bi_response = local_request(
            gateway_url,
            "/api/business-impact-service/v1/feed?company_id=" + COMPANY_ID,
            headers={
                "Authorization": AUTHORIZED_HEADER,
                "X-Service-Key": "synthetic-browser-key",
                "X-User-ID": "00000000-0000-4000-8000-000000000099",
                "X-Role": "spoofed-role",
            },
        )
        require_status(bi_response, 200, "BI route")
        require(state.flag("bi_prefix_stripped"), "BI service prefix was not stripped")
        require(state.flag("bi_bearer_forwarded"), "Bearer token did not reach BI")
        require(state.clean_headers(), "spoofed identity headers reached a synthetic upstream")
        print("PASS Gateway routing, Bearer forwarding, and identity-header stripping")

        catalogue = local_request(gateway_url, "/docs")
        require_status(catalogue, 200, "Gateway docs catalogue")
        require(b"/api/insight-service/docs" in catalogue.body, "Gateway docs omitted Insight link")
        insight_docs = local_request(gateway_url, "/api/insight-service/docs")
        require_status(insight_docs, 200, "Insight docs")
        require(b"/api/insight-service/openapi.json" in insight_docs.body, "Insight docs URL was not prefixed")
        spec_response = local_request(gateway_url, "/api/insight-service/openapi.json")
        require_status(spec_response, 200, "Insight OpenAPI")
        spec = response_json(spec_response, "Insight OpenAPI")
        servers_spec = spec.get("servers")
        paths_spec = spec.get("paths")
        require(
            isinstance(servers_spec, list)
            and bool(servers_spec)
            and isinstance(servers_spec[0], dict)
            and servers_spec[0].get("url") == "/api/insight-service",
            "Insight OpenAPI server prefix is incorrect",
        )
        require(isinstance(paths_spec, dict), "Insight OpenAPI paths are missing")
        require(
            "/v1/chat" in paths_spec
            and "/v1/cards/{card_id}/reanalyze" in paths_spec
            and "/v1/conversations" in paths_spec
            and any(str(path).startswith("/v1/conversations/") for path in paths_spec)
            and any(str(path).startswith("/v1/conversations/") and str(path).endswith("/history") for path in paths_spec)
            and not any(str(path).startswith("/api/insight-service/") for path in paths_spec),
            "Insight OpenAPI chat, reanalysis, or conversation paths are missing or double-prefixed",
        )
        print("PASS Gateway docs catalogue and prefix-aware Insight OpenAPI")

        state.clear_events()
        chat_response = post_gateway(
            gateway_url,
            "/api/insight-service/v1/chat",
            chat_body(),
            CHAT_IDEMPOTENCY_KEY,
            spoof_headers=True,
        )
        require_status(chat_response, 200, "Insight chat")
        chat_result = response_json(chat_response, "Insight chat")
        chat_provenance = chat_result.get("provenance")
        require(chat_result.get("replyId") == "synthetic-reply", "Insight chat reply provenance is missing")
        require(isinstance(chat_provenance, dict), "Insight chat provenance is missing")
        require(
            chat_provenance.get("company_id") == COMPANY_ID
            and chat_provenance.get("company_external_id") == COMPANY_EXTERNAL_ID
            and chat_provenance.get("bi_revision") == 3
            and chat_provenance.get("ml_card_version") == 7
            and chat_provenance.get("bi_context_version") == CONTEXT_VERSION,
            "Insight chat provenance does not match synthetic source versions",
        )
        require(
            state.event_snapshot()
            == ["bi.feed", "bi.card", "bi.snapshot", "ml.context", "ml.card", "ml.chat"],
            "cross-service chat did not follow the expected BI snapshot and ML sequence",
        )
        require(state.flag("ml_chat_identity_valid"), "ML did not receive the trusted Account identity")
        require(state.flag("ml_chat_message_exact"), "ML message was changed")
        require(
            state.flag("ml_chat_conversation_state_not_forwarded"),
            "Insight forwarded conversation history or conversation ID to ML",
        )
        require(state.flag("ml_chat_snapshot_not_forwarded"), "BI snapshot was concatenated into the ML message")

        conversation_id = chat_response.headers.get("x-conversation-id")
        if not conversation_id:
            candidate = chat_result.get("conversation_id") or chat_result.get("conversationId")
            conversation_id = candidate if isinstance(candidate, str) else None
        require(bool(conversation_id), "Insight chat omitted its conversation ID")
        conversation_path = "/api/insight-service/v1/conversations/" + quote(conversation_id or "", safe="")
        owner_headers = {"Authorization": AUTHORIZED_HEADER}
        conversation_list = local_request(
            gateway_url,
            "/api/insight-service/v1/conversations?"
            + urlencode({"company_id": COMPANY_ID, "limit": "20"}),
            headers=owner_headers,
        )
        require_status(conversation_list, 200, "Conversation list")
        require(
            conversation_id.encode("utf-8") in conversation_list.body,
            "new chat was absent from conversation list",
        )
        conversation_metadata = local_request(
            gateway_url,
            conversation_path + "?" + urlencode({"company_id": COMPANY_ID}),
            headers=owner_headers,
        )
        require_status(conversation_metadata, 200, "Conversation metadata")
        history_query = urlencode({"company_id": COMPANY_ID, "after_sequence": "0", "limit": "20"})
        history_before_restart = local_request(
            gateway_url,
            conversation_path + "/history?" + history_query,
            headers=owner_headers,
        )
        require_status(history_before_restart, 200, "Conversation history before restart")
        require(
            CHAT_MESSAGE.encode("utf-8") in history_before_restart.body
            and b"synthetic response" in history_before_restart.body,
            "conversation history omitted the chat turns",
        )
        ml_after_chat = state.ml_work_count()

        stop_process(insight_process)
        insight_process, restarted_url = start_process(
            insight_binary,
            insight_env,
            "/readyz",
            "Insight restart",
            processes,
            listen_address=insight_env["LISTEN_ADDR"],
        )
        require(restarted_url == insight_url, "Insight did not restart on its original listener address")
        history_after_restart = local_request(
            gateway_url,
            conversation_path + "/history?" + history_query,
            headers=owner_headers,
        )
        require_status(history_after_restart, 200, "Conversation history after restart")
        require(
            history_after_restart.body == history_before_restart.body,
            "conversation history did not survive Insight restart",
        )
        chat_replay = post_gateway(
            gateway_url,
            "/api/insight-service/v1/chat",
            chat_body(),
            CHAT_IDEMPOTENCY_KEY,
        )
        require_status(chat_replay, 200, "Chat idempotency replay after restart")
        require(chat_replay.body == chat_response.body, "chat replay after restart changed its original response")
        original_conversation_header = chat_response.headers.get("x-conversation-id")
        if original_conversation_header:
            require(
                chat_replay.headers.get("x-conversation-id") == original_conversation_header,
                "chat replay after restart changed its conversation header",
            )
        require(state.ml_work_count() == ml_after_chat, "chat replay after restart performed additional ML work")
        print("PASS persistent conversation history and durable chat replay after Insight restart")
        print("PASS Gateway → Insight → BI snapshot → ML chat and response provenance")

        baseline_ml = state.ml_work_count()
        baseline_bi_feed = state.count("bi.feed")
        unauth = post_gateway(
            gateway_url,
            "/api/insight-service/v1/chat",
            chat_body(),
            CHAT_IDEMPOTENCY_KEY,
            authorization=None,
            spoof_headers=True,
        )
        require_status(unauth, 401, "Unauthenticated chat")
        require(
            state.ml_work_count() == baseline_ml and state.count("bi.feed") == baseline_bi_feed,
            "unauthenticated chat reached BI or ML",
        )

        denied = post_gateway(
            gateway_url,
            "/api/insight-service/v1/chat",
            chat_body(),
            CHAT_IDEMPOTENCY_KEY,
            authorization=DENIED_HEADER,
            spoof_headers=True,
        )
        require_status(denied, 403, "Membership-denied chat")
        require(
            state.ml_work_count() == baseline_ml,
            "membership-denied chat reached ML",
        )
        require(state.clean_headers(), "spoofed identity headers reached BI or ML")
        print("PASS unauthenticated and BI-denied requests stop before ML")

        reanalyze_path = f"/api/insight-service/v1/cards/{CARD_ID}/reanalyze"
        reanalyze_body = json.dumps(
            {
                "company_id": COMPANY_ID,
                "revision": 3,
                "instruction": "synthetic bounded reanalysis",
            },
            separators=(",", ":"),
        ).encode("utf-8")
        first = post_gateway(
            gateway_url,
            reanalyze_path,
            reanalyze_body,
            REANALYZE_IDEMPOTENCY_KEY,
        )
        require_status(first, 200, "First reanalysis")
        first_result = response_json(first, "First reanalysis")
        first_card = first_result.get("card")
        first_provenance = first_result.get("provenance")
        require(isinstance(first_card, dict) and first_card.get("version") == 8, "ML rebuild did not advance the card version")
        require(isinstance(first_provenance, dict), "Reanalysis provenance is missing")
        require(
            first_provenance.get("bi_revision") == 3
            and first_provenance.get("ml_card_version_before") == 7
            and first_provenance.get("ml_card_version_after") == 8
            and first_provenance.get("bi_revision_unchanged") is True,
            "reanalysis provenance does not show unchanged BI revision and advanced ML version",
        )
        require(state.rebuilds() == 1 and state.version() == 8, "synthetic ML rebuild count is incorrect")

        ml_before_replay = state.ml_work_count()
        replay = post_gateway(
            gateway_url,
            reanalyze_path,
            reanalyze_body,
            REANALYZE_IDEMPOTENCY_KEY,
        )
        require_status(replay, 200, "Idempotent reanalysis replay")
        require(replay.body == first.body, "idempotent replay changed its original response")
        require(
            state.rebuilds() == 1
            and state.version() == 8
            and state.ml_work_count() == ml_before_replay,
            "idempotent replay performed additional ML work",
        )

        stale = post_gateway(
            gateway_url,
            reanalyze_path,
            reanalyze_body,
            REANALYZE_NEW_KEY,
        )
        require_status(stale, 409, "New-key reanalysis with stale BI ML-card version")
        stale_payload = response_json(stale, "New-key stale reanalysis")
        error = stale_payload.get("error")
        require(isinstance(error, dict) and error.get("code") == "ml_card_conflict", "stale ML version was not rejected by Insight preflight")
        require(
            state.rebuilds() == 1 and state.version() == 8,
            "stale reanalysis caused an additional ML mutation",
        )
        print("PASS reanalysis version provenance, idempotent replay, and stale-version conflict")

        readiness = local_request(gateway_url, "/readyz", timeout=HTTP_TIMEOUT)
        require_status(readiness, 200, "Gateway readiness with all synthetic upstreams")
        ready_payload = response_json(readiness, "Gateway readiness")
        upstreams = ready_payload.get("upstreams")
        require(
            isinstance(upstreams, dict)
            and all(upstreams.get(name) == "ready" for name in ("account-service", "business-impact-service", "insight-service")),
            "Gateway readiness did not include all three upstreams",
        )

        ml.close()
        degraded = local_request(gateway_url, "/readyz", timeout=HTTP_TIMEOUT)
        require_status(degraded, 503, "Gateway readiness with synthetic ML stopped")
        liveness = local_request(gateway_url, "/healthz", timeout=HTTP_TIMEOUT)
        require_status(liveness, 200, "Gateway liveness with synthetic ML stopped")
        require(state.clean_headers(), "spoofed identity headers reached a synthetic upstream")
        print("PASS readiness dependency checks and independent liveness")
    finally:
        for process in reversed(processes):
            stop_process(process)
        for server in reversed(servers):
            server.close()


def main() -> int:
    if not GATEWAY_DIR.is_dir() or not INSIGHT_DIR.is_dir():
        print("FAIL expected Gateway and Insight checkouts under sibling repos directories", file=sys.stderr)
        return 1
    try:
        database_url = isolated_smoke_database_url()
        module_cache = isolated_go_module_cache()
        with tempfile.TemporaryDirectory(prefix="alfa-local-smoke-") as raw_tmp:
            run_smoke(Path(raw_tmp), database_url, module_cache)
        print("RESULT local synthetic cross-service smoke passed")
        return 0
    except SmokeFailure as exc:
        print(f"FAIL {exc}", file=sys.stderr)
        return 1
    except Exception as exc:
        print(f"FAIL unexpected {type(exc).__name__}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
