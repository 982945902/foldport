"""Relay paired experiment requests and record only provider accounting evidence."""

from contextlib import closing, contextmanager, suppress
from http.client import HTTPConnection, HTTPException, HTTPSConnection, IncompleteRead, InvalidURL
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Lock, Thread
from time import monotonic
from urllib.parse import urlsplit
import zlib

if __package__:
    from .fold_cache import emit as _emit, encode
else:
    from fold_cache import emit as _emit, encode


HOP_HEADERS = {
    "connection", "content-length", "expect", "host", "keep-alive", "proxy-authenticate",
    "proxy-authorization", "proxy-connection", "te", "trailer", "transfer-encoding", "upgrade",
}
TERMINAL = {
    "response.completed": "completed", "response.incomplete": "incomplete",
    "response.failed": "failed", "response.cancelled": "cancelled",
}
DELTAS = {
    "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta",
    "response.custom_tool_call_input.delta",
}
CACHE_READ_FIELDS = ("cached_tokens", "cache_read_tokens", "cache_read_input_tokens")
CACHE_WRITE_FIELDS = ("cache_write_tokens", "cache_creation_input_tokens", "cache_creation_tokens",
                      "cache_write_input_tokens")
IO_ERRORS = (OSError, HTTPException)
CHUNK_SIZE = 65536
_EMIT_LOCK = Lock()


def emit(**values):
    with _EMIT_LOCK:
        _emit(**values)


def _headers(headers):
    excluded = HOP_HEADERS | {field.strip().lower() for name, value in headers
                              if name.lower() == "connection" for field in value.split(",")}
    return ((name, value) for name, value in headers if name.lower() not in excluded)


def _object(value):
    return value if isinstance(value, dict) else {}


def _json_object(data):
    try:
        value = json.loads(data)
    except (ValueError, RecursionError):
        return None
    return value if isinstance(value, dict) else None


def _token(*counts):
    return next((count for count in counts if type(count) is int and count >= 0), None)


def _cache_token(sources, fields, default):
    counts = [source[field] for source in sources for field in fields if field in source]
    return _token(*counts) if counts else default


def _tokens(usage):
    detail_fields = ("input_tokens_details", "prompt_tokens_details")
    input_details, prompt_details = (usage.get(field, {}) for field in detail_fields)
    details = (_object(input_details), _object(prompt_details))
    input_tokens = _token(usage.get("input_tokens"))
    prompt_tokens = _token(usage.get("prompt_tokens"))
    total = _token(input_tokens, prompt_tokens)
    # Anthropic's input_tokens excludes its separate read and creation counters.
    exclusive = (input_tokens is not None and prompt_tokens is None
                 and ("cache_read_input_tokens" in usage or "cache_creation_input_tokens" in usage)
                 and "cached_tokens" not in usage
                 and not any("cached_tokens" in detail for detail in details))
    sources = (usage, *details) if exclusive else (*details, usage)
    optional = 0 if total is not None and all(isinstance(raw, dict) for raw in (input_details, prompt_details)) else None
    # Aggregate-only Chat usage does not disclose the cache breakdown.
    cache_read = _cache_token(sources, CACHE_READ_FIELDS, optional if exclusive else None)
    cache_write = _cache_token(sources, CACHE_WRITE_FIELDS, optional if exclusive or cache_read is not None else None)
    uncached = _token(usage.get("uncached_input_tokens"), *(detail.get("uncached_tokens") for detail in details))
    if uncached is None and total is not None:
        if exclusive:
            uncached = total
        elif cache_read is not None and cache_write is not None and cache_read + cache_write <= total:
            uncached = total - cache_read - cache_write
    return {"uncached_input": uncached, "cache_read": cache_read, "cache_write": cache_write,
            "output": _token(usage.get("output_tokens"), usage.get("completion_tokens"))}


def _connection(endpoint, timeout):
    cls = HTTPSConnection if endpoint.scheme == "https" else HTTPConnection
    return cls(endpoint.hostname, endpoint.port, timeout=timeout)


def _endpoint(url):
    endpoint = urlsplit(url)
    if (endpoint.scheme not in {"http", "https"} or not endpoint.hostname
            or endpoint.username is not None or endpoint.password is not None or endpoint.fragment):
        raise ValueError("expected a credential-free HTTP(S) URL")
    return endpoint


def _response_chunks(response):
    while chunk := response.read1(CHUNK_SIZE):
        yield chunk
    if response.length:
        raise IncompleteRead(b"", response.length)


class _ResponseBody:
    def __init__(self, headers, event):
        content_type = headers.get("Content-Type", "").split(";", 1)[0].strip().lower()
        encoding = headers.get("Content-Encoding", "").strip().lower()
        self.sse = content_type == "text/event-stream"
        self.inspectable = encoding in {"", "identity", "gzip"}
        self.decoder = zlib.decompressobj(wbits=31) if encoding == "gzip" else None
        self.event = event
        self.body = bytearray()
        self.line = bytearray()
        self.kind = None
        self.data = []
        self.first = True
        self.skip_lf = False

    def feed(self, chunk):
        if not self.inspectable:
            return
        if self.decoder:
            try:
                chunk = self.decoder.decompress(chunk)
            except zlib.error:
                self.inspectable = False
                return
        if not self.sse:
            self.body.extend(chunk)
            return
        # SSE permits CR, LF, and CRLF, including CRLF split across chunks.
        if not chunk:
            return
        if self.skip_lf:
            chunk = chunk.removeprefix(b"\n")
        self.skip_lf = chunk.endswith(b"\r")
        lines = chunk.replace(b"\r\n", b"\n").replace(b"\r", b"\n").split(b"\n")
        if len(lines) == 1:
            self.line.extend(lines[0])
            return
        self.line.extend(lines[0])
        self._line(bytes(self.line))
        self.line.clear()
        for line in lines[1:-1]:
            self._line(line)
        self.line.extend(lines[-1])

    def _line(self, line):
        if self.first:
            line = line.removeprefix(b"\xef\xbb\xbf")
            self.first = False
        if not line:
            if self.data:
                self.event(self.kind, _json_object(b"\n".join(self.data)))
            self.kind = None
            self.data.clear()
            return
        field, _, value = line.partition(b":")
        value = value.removeprefix(b" ")
        if field == b"event":
            self.kind = value.decode("utf-8", errors="replace")
        elif field == b"data":
            self.data.append(value)

    def finish(self):
        if self.decoder and not self.decoder.eof:
            self.inspectable = False
        if self.inspectable and not self.sse:
            return _json_object(self.body)
        return None


def _stream_kind(kind, value):
    if kind and kind != "message":
        return kind
    kind = value.get("type")
    return kind if isinstance(kind, str) else None


def _has_delta(kind, value):
    if kind in DELTAS and value.get("delta"):
        return True
    choices = value.get("choices")
    if not isinstance(choices, list):
        return False
    for choice in choices:
        delta = _object(_object(choice).get("delta"))
        if any(delta.get(field) for field in ("content", "refusal", "tool_calls", "function_call")):
            return True
    return False


class _Accounting:
    def __init__(self, start, main):
        self.start = start
        self.main = main
        self.ttft_ms = None
        self.usage = {}
        self.models = set()
        self.state = None

    def response(self, value):
        model = value.get("model")
        if isinstance(model, str) and model:
            self.models.add(model)
        for field, count in _object(value.get("usage")).items():
            if isinstance(count, dict):
                details = self.usage.get(field)
                if not isinstance(details, dict):
                    details = self.usage[field] = {}
                details.update((key, value) for key, value in count.items() if value is not None or key not in details)
            elif count is not None or field not in self.usage:
                self.usage[field] = count
        status = value.get("status")
        if status in TERMINAL.values():
            self.state = status
        if value.get("error") is not None and self.state is None:
            self.state = "error"

    def event(self, kind, value):
        value = _object(value)
        kind = _stream_kind(kind, value)
        if self.ttft_ms is None and _has_delta(kind, value):
            self.ttft_ms = (monotonic() - self.start) * 1000
        self.response(value)
        self.response(_object(value.get("response")))
        if kind == "message_start":
            self.response(_object(value.get("message")))
        if kind in TERMINAL:
            self.state = TERMINAL[kind]
        elif kind == "error":
            self.state = "error"

    def route(self, args, status, headers):
        provider = headers.get("X-Magpie-Provider")
        route_model = headers.get("X-Magpie-Model")
        model = route_model or (next(iter(self.models)) if len(self.models) == 1 else None)
        event = {"status": status, "provider": provider, "route_model": route_model, "model": model}
        if self.main:
            if ((provider and provider != args.provider) or (route_model and route_model != args.model)
                    or (provider and route_model and self.models - {args.model})):
                event["issue"] = "route_drift"
            elif status is not None and 200 <= status < 300 and not (provider and route_model):
                event["issue"] = "route_missing"
        return event

    def ledger(self, args, status, headers, transport_error, downstream_error):
        event = self.route(args, status, headers)
        event.update(elapsed_ms=(monotonic() - self.start) * 1000, ttft_ms=self.ttft_ms, tokens=_tokens(self.usage))
        # An inclusive provider total is usable for volume even when billing
        # categories are absent. Anthropic's separate cache counts are additive.
        if any(event["tokens"][k] is None for k in ("uncached_input", "cache_read", "cache_write")):
            total = _token(self.usage.get("prompt_tokens"))
            if total is None and not any(k in self.usage for k in ("cache_read_input_tokens", "cache_creation_input_tokens")):
                total = _token(self.usage.get("input_tokens"))
            if total is not None:
                event["input_total"] = total
        if self.state:
            event["response_status"] = self.state
        if transport_error:
            event["transport_error"] = True
        if downstream_error:
            event["downstream_error"] = True
        return event


class _Observation:
    def __init__(self):
        self.url = None
        self._stage = ""
        self._session = ""
        self._events = []
        self._main_results = {}
        self._last_main_stage = None
        self._lock = Lock()

    @property
    def stage(self):
        with self._lock:
            return self._stage

    @stage.setter
    def stage(self, stage):
        self.begin_stage(stage)

    def begin_stage(self, stage):
        with self._lock:
            self._stage = stage
            self._main_results.pop(stage, None)

    @property
    def session(self):
        with self._lock:
            return self._session

    @session.setter
    def session(self, session_id):
        self.set_session(session_id)

    def set_session(self, session_id):
        with self._lock:
            if self._session != session_id:
                self._session = session_id
                self._main_results.clear()
                self._last_main_stage = None

    @property
    def events(self):
        with self._lock:
            return self._events.copy()

    @property
    def last_main_request(self):
        with self._lock:
            return self._main_results.get(self._last_main_stage, (None, None, None))[2]

    def main_result(self, stage):
        with self._lock:
            call, event, projection = self._main_results.get(stage, (None, None, None))
            return event, projection, call is not None

    def begin_call(self, main):
        with self._lock:
            call = None
            if main:
                call = object()
                self._main_results[self._stage] = (call, None, None)
                self._last_main_stage = self._stage
            return self._stage, self._session, call

    def observe_main_headers(self, event, call, projection):
        with self._lock:
            self._publish_main_result(event, call, projection)

    def _publish_main_result(self, event, call, projection):
        stage = event["stage"]
        latest = self._main_results.get(stage)
        if latest and latest[0] is call:
            self._main_results[stage] = (call, event, projection)

    def record(self, event, call=None, projection=None):
        with self._lock:
            if call is not None:
                self._publish_main_result(event, call, projection)
            self._events.append(event)
            emit(**event)


class _ObserverServer(ThreadingHTTPServer):
    # Wait for in-flight accounting before the runner finalizes an arm.
    daemon_threads = False


class _DownstreamRequestError(Exception):
    pass


def _read_request(read, size):
    try:
        return read(size)
    except OSError as error:
        raise _DownstreamRequestError("downstream request read failed") from error


def _request_size(value, base):
    try:
        size = int(value, base)
    except ValueError as error:
        raise _DownstreamRequestError("invalid request size") from error
    if size < 0:
        raise _DownstreamRequestError("invalid request size")
    return size


def _copy_request(handler, connection, capture):
    transfer = handler.headers.get("Transfer-Encoding", "").strip().lower()
    if transfer and transfer != "chunked":
        raise _DownstreamRequestError("unsupported request transfer encoding")
    if transfer:
        connection.putheader("Transfer-Encoding", "chunked")
        connection.endheaders()
        while True:
            line = _read_request(handler.rfile.readline, CHUNK_SIZE)
            if not line.endswith(b"\r\n"):
                raise _DownstreamRequestError("incomplete request chunk header")
            size = _request_size(line.split(b";", 1)[0], 16)
            connection.send(line)
            if not size:
                while trailer := _read_request(handler.rfile.readline, CHUNK_SIZE):
                    if not trailer.endswith(b"\r\n"):
                        break
                    connection.send(trailer)
                    if trailer == b"\r\n":
                        return
                raise _DownstreamRequestError("incomplete request trailers")
            _copy_length(handler.rfile, connection, size, capture)
            ending = _read_request(handler.rfile.read, 2)
            if ending != b"\r\n":
                raise _DownstreamRequestError("incomplete request chunk ending")
            connection.send(ending)
    else:
        length = _request_size(handler.headers.get("Content-Length", "0"), 10)
        connection.putheader("Content-Length", str(length))
        connection.endheaders()
        _copy_length(handler.rfile, connection, length, capture)


def _copy_length(source, connection, remaining, capture):
    while remaining:
        chunk = _read_request(source.read, min(CHUNK_SIZE, remaining))
        if not chunk:
            raise _DownstreamRequestError("incomplete request body")
        connection.send(chunk)
        if capture is not None:
            capture.extend(chunk)
        remaining -= len(chunk)


@contextmanager
def observe(args, pair_id, scenario, arm):
    """Yield an isolated loopback relay with an in-memory main projection and request ledger."""
    proxy = _endpoint(args.proxy)
    if proxy.query:
        raise ValueError("expected a proxy base URL without a query")
    observation = _Observation()

    class Observer(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def setup(self):
            self.request.settimeout(args.timeout)
            super().setup()

        def do_POST(self):
            self.close_connection = True
            path = self.path.partition("?")[0] if self.path.startswith("/") else "unknown"
            main = path == "/v1/responses"
            stage, session, call = observation.begin_call(main)
            event = {"event": "request", "pair_id": pair_id, "scenario": scenario, "arm": arm,
                     "stage": stage, "operation": "main" if main else path}
            if session:
                event["session"] = session
            capture = bytearray() if main else None
            projection = None
            accounting = _Accounting(monotonic(), main)
            status, headers = None, {}
            transport_error = downstream_error = sent_headers = False
            try:
                with closing(_connection(proxy, args.timeout)) as connection:
                    if not self.path.startswith("/"):
                        raise _DownstreamRequestError("expected an origin-form request target")
                    try:
                        connection.putrequest("POST", proxy.path.rstrip("/") + self.path, skip_accept_encoding=True)
                        for name, value in _headers(list(self.headers.raw_items())):
                            connection.putheader(name, value)
                    except (InvalidURL, ValueError) as error:
                        raise _DownstreamRequestError("invalid request target or headers") from error
                    _copy_request(self, connection, capture)
                    if capture is not None:
                        value = _object(_json_object(capture))
                        projection = {"stage": stage, "session": session,
                                      **{field: value.get(field) for field in ("model", "input", "tools")}}
                        del capture, value
                    with connection.getresponse() as response:
                        status, headers = response.status, response.headers
                        if main and not 200 <= status < 300:
                            # The client can stop reading as soon as it sees the status.
                            observation.observe_main_headers({**event, **accounting.route(args, status, headers)},
                                                             call, projection)
                        body = _ResponseBody(headers, accounting.event)
                        has_body = status not in {204, 304} and status >= 200
                        try:
                            sent_headers = True
                            self.send_response_only(status)
                            for name, value in _headers(response.getheaders()):
                                self.send_header(name, value)
                            self.send_header("Connection", "close")
                            if has_body:
                                self.send_header("Transfer-Encoding", "chunked")
                            self.end_headers()
                        except OSError:
                            downstream_error = True
                        for chunk in _response_chunks(response):
                            body.feed(chunk)
                            if has_body and not downstream_error:
                                try:
                                    self.wfile.write(f"{len(chunk):x}\r\n".encode())
                                    self.wfile.write(chunk)
                                    self.wfile.write(b"\r\n")
                                except OSError:
                                    downstream_error = True
                        value = body.finish()
                        if value is not None:
                            accounting.response(value)
                        if main and body.sse and accounting.state is None:
                            accounting.state = "truncated"
            except _DownstreamRequestError:
                downstream_error = True
            except (*IO_ERRORS, ValueError):
                transport_error = True
            finally:
                observation.record({**event, **accounting.ledger(args, status, headers, transport_error, downstream_error)},
                                   call, projection)

            with suppress(OSError):
                if not sent_headers:
                    self.send_error(502, "Paired upstream unavailable")
                elif not transport_error and not downstream_error and has_body:
                    self.wfile.write(b"0\r\n\r\n")

        def log_message(self, *_):
            pass

    with _ObserverServer(("127.0.0.1", 0), Observer) as server:
        observation.url = f"http://127.0.0.1:{server.server_port}"
        worker = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
        worker.start()
        try:
            yield observation
        finally:
            server.shutdown()
            worker.join()


def post_json(url, payload, headers, timeout, *, route_headers=None):
    """POST a JSON operation and return its JSON object or terminal Responses event."""
    endpoint = _endpoint(url)
    target = (endpoint.path or "/") + ("?" + endpoint.query if endpoint.query else "")
    request_headers = {name.lower(): value for name, value in _headers(list(headers.items()))}
    request_headers.setdefault("content-type", "application/json")
    request_headers.setdefault("accept", "application/json, text/event-stream")
    result, items, streamed_error = None, {}, False

    def event(kind, value):
        nonlocal result, streamed_error
        if value is None:
            streamed_error |= kind == "error"
            return
        kind = _stream_kind(kind, value)
        if kind == "response.output_item.done" and type(value.get("output_index")) is int:
            item = value.get("item")
            if isinstance(item, dict):
                items[value["output_index"]] = item
        if kind in TERMINAL and isinstance(value.get("response"), dict):
            result = value["response"]
            result.setdefault("status", TERMINAL[kind])
        elif value.get("jsonrpc") == "2.0" and "id" in value and value["id"] == payload.get("id"):
            result = value
        elif kind == "error":
            streamed_error = True

    try:
        with closing(_connection(endpoint, timeout)) as connection:
            connection.request("POST", target, encode(payload), request_headers)
            with connection.getresponse() as response:
                if route_headers is not None:
                    route_headers.update(status=response.status, provider=response.getheader("X-Magpie-Provider"),
                                         model=response.getheader("X-Magpie-Model"))
                if not 200 <= response.status < 300:
                    raise ValueError(f"HTTP {response.status}")
                body = _ResponseBody(response.headers, event)
                for chunk in _response_chunks(response):
                    body.feed(chunk)
                    if result is not None and result.get("jsonrpc") == "2.0" and not streamed_error:
                        return result
                value = body.finish()
    except IO_ERRORS:
        raise ValueError("POST transport failed") from None
    if not body.inspectable:
        raise ValueError("unsupported or invalid response encoding")
    if not body.sse:
        if value is None:
            raise ValueError("invalid JSON response object")
        return value
    if streamed_error or result is None:
        raise ValueError("SSE response failed" if streamed_error else "SSE response ended without a terminal object")
    if items and not result.get("output"):
        result["output"] = [item for _, item in sorted(items.items())]
    return result
