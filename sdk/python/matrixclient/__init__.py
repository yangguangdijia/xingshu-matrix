"""Read-only Matrix contract client, using only the Python standard library."""

import json
import re
from urllib.error import HTTPError
from urllib.parse import quote, urlencode, urlsplit, urlunsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener
from uuid import uuid4

__all__ = ["APIError", "Client"]

_SEGMENT = re.compile(r"(?:[a-zA-Z0-9_.-]+|\{[a-zA-Z0-9_-]+\})\Z")
_MAX_RESPONSE = 16 << 20


class APIError(Exception):
    """An HTTP or Matrix business error; the server message is not logged."""

    def __init__(self, status, code, message, request_id):
        self.status = status
        self.code = code
        self.message = message
        self.request_id = request_id
        super().__init__(f"matrix API: HTTP {status}, code {code}")


class _NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _valid_segment(segment):
    return bool(_SEGMENT.fullmatch(segment)) and segment not in (".", "..")


def _get_operations(snapshot):
    try:
        doc = json.loads(snapshot)
        if (doc["openapi"], doc["x-matrix-contract-snapshot"]) != (
            "3.0.3", "matrix-stable-v1"
        ):
            raise ValueError("matrix-stable-v1 snapshot required")
        ops = {}
        for path, methods in doc["paths"].items():
            op = methods.get("get")
            if op is None:
                continue
            op_id = op["operationId"]
            if (
                not isinstance(op_id, str)
                or not op_id
                or op_id in ops
                or op["x-stability"] != "stable"
                or not path.startswith("/api/v1/")
            ):
                raise ValueError("invalid stable GET operation")
            parts = path[1:].split("/")
            params = [part[1:-1] for part in parts if part.startswith("{")]
            declared = [p["name"] for p in op.get("parameters", []) if p["in"] == "path"]
            if (
                not all(_valid_segment(part) for part in parts)
                or len(params) != len(set(params))
                or sorted(params) != sorted(declared)
            ):
                raise ValueError("invalid stable route path or parameters")
            ops[op_id] = parts, set(params)
    except (AttributeError, KeyError, TypeError) as exc:
        raise ValueError("invalid Matrix stable snapshot") from exc
    if not ops:
        raise ValueError("snapshot has no stable GET operations")
    return ops


class Client:
    """Use a local stable snapshot (JSON bytes or str); construction is offline.

    base_url is the Matrix origin with an optional reverse-proxy path prefix.
    Calls send the explicitly supplied bearer token, never following redirects.
    """

    def __init__(self, base_url, token, snapshot, *, timeout=30):
        base = urlsplit(base_url)
        parts = base.path.strip("/").split("/") if base.path.strip("/") else []
        if (
            base.scheme not in ("http", "https")
            or not base.hostname
            or base.username is not None
            or "?" in base_url
            or "#" in base_url
            or any(ch.isspace() or ord(ch) < 32 for ch in base_url)
            or "\\" in base.netloc
            or "%" in base.netloc
            or base.path.startswith("//")
            or base.path.endswith("//")
            or not all(_valid_segment(part) and not part.startswith("{") for part in parts)
        ):
            raise ValueError("matrix client requires an http(s) origin and optional plain path prefix")
        if not token or any(ord(ch) < 33 or ord(ch) > 126 for ch in token):
            raise ValueError("matrix client requires a bearer token without whitespace")
        if timeout <= 0:
            raise ValueError("timeout must be positive")
        self._base = base
        self._token = token
        self._timeout = timeout
        self._gets = _get_operations(snapshot)
        self._http = build_opener(_NoRedirect())

    def get(self, operation_id, *, path_params=None, query=None, request_id=None):
        """Call a stable GET by operationId and return the envelope's data."""
        if operation_id not in self._gets:
            raise ValueError("unknown stable GET operation")
        parts, expected = self._gets[operation_id]
        supplied = {} if path_params is None else path_params
        if set(supplied) != expected:
            raise ValueError("incorrect path parameters")
        resolved = []
        for part in parts:
            if part.startswith("{"):
                value = supplied[part[1:-1]]
                if (
                    not isinstance(value, str)
                    or not value
                    or value in (".", "..")
                    or any(ch in value for ch in "/\\%\x00")
                ):
                    raise ValueError("invalid path parameter")
                part = quote(value, safe="")
            resolved.append(part)
        path = self._base.path.rstrip("/") + "/" + "/".join(resolved)
        url = urlunsplit((self._base.scheme, self._base.netloc, path, urlencode(query or {}, doseq=True), ""))
        headers = {
            "Authorization": "Bearer " + self._token,
            "Accept": "application/json",
            "X-Contract-Version": "1",
        }
        headers["X-Request-Id"] = request_id or uuid4().hex
        req = Request(url, headers=headers, method="GET")
        try:
            response = self._http.open(req, timeout=self._timeout)
        except HTTPError as err:
            response = err
        with response:
            status = response.code
            rid = response.headers.get("X-Request-Id", "")
            body = response.read(_MAX_RESPONSE + 1)
        if len(body) > _MAX_RESPONSE:
            raise ValueError("matrix API response exceeds 16 MiB")
        try:
            env = json.loads(body)
        except (ValueError, UnicodeError):
            env = None
        code = message = None
        if isinstance(env, dict):
            if type(env.get("code")) is int:
                code = env["code"]
            if isinstance(env.get("message"), str):
                message = env["message"]
            if not rid and isinstance(env.get("request_id"), str):
                rid = env["request_id"]
        if not 200 <= status < 300 or code not in (None, 0):
            raise APIError(status, code, message, rid)
        if code is None or message is None or "data" not in env:
            raise ValueError("matrix API returned an invalid response envelope")
        return env["data"]
