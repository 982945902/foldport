#!/usr/bin/env python3
"""Measure real Responses cache usage through an isolated Foldport gateway."""

import argparse
from contextlib import closing, contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from math import isfinite
from pathlib import Path
import random
import re
import sqlite3
from statistics import median
import string
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Thread
from time import monotonic, sleep
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import Request, urlopen
from uuid import uuid4


LOOKUP = {
    "type": "function", "name": "cache_probe_lookup", "description": "Read the next synthetic event.",
    "strict": True, "parameters": {"type": "object", "properties": {}, "additionalProperties": False},
}
COMPRESS = {
    "type": "function", "name": "compress", "description": "Foldport history compression.",
    "strict": True, "parameters": {"type": "object", "properties": {"content": {"type": "string"}},
                                   "required": ["content"], "additionalProperties": False},
}
SUMMARY = "The discarded synthetic draft contained arbitrary observations. Continue the synthetic event lookup."
SPAN = re.compile(r"m[0-9]{5,}_[0-9a-f]{24}–m[0-9]{5,}_[0-9a-f]{24}")
STATE_HEADERS = {"content-type", "x-magpie-model", "x-magpie-provider"}


class Inconclusive(Exception):
    """The route did not report the fields needed to judge the experiment."""


def encode(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False).encode()


def emit(**values):
    print(json.dumps(values, separators=(",", ":")), flush=True)


def post(url, payload, timeout, headers):
    data = payload if isinstance(payload, bytes) else encode(payload)
    request = Request(url, data, {"Content-Type": "application/json", **headers})
    try:
        return urlopen(request, timeout=timeout)
    except HTTPError as error:
        return error


@contextmanager
def observe_upstream(args):
    captured = {}

    class Observer(BaseHTTPRequestHandler):
        def do_POST(self):
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            sample = self.headers["X-Cache-Probe-Sample"]
            captured[sample] = json.loads(raw)
            try:
                with post(args.proxy.rstrip("/") + self.path, raw, args.timeout, {}) as response:
                    content = response.read()
                    self.send_response(response.status)
                    for name, value in response.headers.items():
                        if name.lower() in STATE_HEADERS:
                            self.send_header(name, value)
                    self.send_header("Content-Length", str(len(content)))
                    self.end_headers()
                    self.wfile.write(content)
            except OSError:
                self.send_error(502, "Cache probe upstream unavailable")

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Observer) as server:
        worker = Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}", captured
        finally:
            server.shutdown()
            worker.join()


def config(upstream):
    plugins = [{"use": "responses"}, {"use": "archive", "config": {"retention": "0s"}}]
    capture = {"id": "capture", "op": "archive.capture"}
    project = {"id": "fold", "op": "history.project", "needs": ["capture"]}

    def profile(folded):
        nodes = [capture]
        selected = plugins.copy()
        routes = {"POST /v1/responses": {"endpoint": "responses", "workflow": "probe"}}
        if folded:
            selected.extend([{"use": "retrieve"}, {"use": "quiet_history"},
                             {"use": "history", "config": {"author": "model", "keep_recent": 1,
                                                            "trigger_bytes": 2048, "block_bytes": 2048}},
                             {"use": "mcp"}])
            nodes.append(project)
            routes["POST /mcp"] = {"endpoint": "mcp"}
        return {"plugins": selected, "routes": routes,
                "workflows": {"probe": {"nodes": nodes, "output": nodes[-1]["id"]}}}

    return {"upstream": upstream, "default_profile": "control", "storage_groups": ["probe"],
            "profiles": {"control": profile(False), "folded": profile(True)}}


@contextmanager
def gateway(args, root, config_path):
    log_path = root / "gateway.log"
    with log_path.open("w+") as log:
        process = subprocess.Popen([args.gateway, "-config", str(config_path), "-state", str(root / "state"),
                                    "-listen", "127.0.0.1:0"], stdout=log, stderr=log)
        try:
            deadline = monotonic() + args.timeout
            while monotonic() < deadline:
                log.seek(0)
                text = log.read()
                match = re.search(r"Foldport listening on (127\.0\.0\.1:[0-9]+)", text)
                if match:
                    break
                if process.poll() is not None:
                    raise ValueError(f"isolated Foldport could not start: {text.strip()}")
                sleep(0.025)
            else:
                raise ValueError("isolated Foldport startup timed out")
            yield "http://" + match[1]
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


def snapshot(root, session, expected_requests, timeout):
    database = root / "state" / "prompt-metrics.sqlite"
    deadline = monotonic() + min(timeout, 3)
    with closing(sqlite3.connect(database.as_uri() + "?mode=ro", uri=True, timeout=1)) as connection:
        while monotonic() < deadline:
            row = connection.execute("SELECT requests, snapshot FROM prompt_metrics WHERE session = ?", (session,)).fetchone()
            if row and row[0] >= expected_requests:
                if row[0] != expected_requests:
                    raise ValueError("unexpected count of provider-success snapshots")
                return json.loads(row[1])
            sleep(0.025)
    raise ValueError("provider success did not create a snapshot")


def transcript(nonce):
    source = random.Random(nonce)

    def words(count):
        return " ".join("".join(source.choices(string.ascii_lowercase, k=7)) for _ in range(count))

    return [
        {"role": "developer", "content": f"Synthetic cache probe {nonce}. Acknowledge the latest event with OK."},
        {"role": "user", "content": "Reference vocabulary for this synthetic test: " + words(650)},
        {"role": "assistant", "content": "Discardable draft: " + words(1000)},
        {"role": "user", "content": "More test vocabulary: " + words(350) + "\nAcknowledge with OK."},
    ]


def measure(args, root, url, captured, session, pair, arm, stage, request_number, history, profile):
    sample = f"{session}-{stage}"
    headers = {"X-Foldport-Session": session, "X-Foldport-Profile": profile,
               "X-Cache-Probe-Sample": sample}
    offer = stage == "offer"
    selected_tool = COMPRESS if offer else LOOKUP
    payload = {"model": args.model, "input": history, "store": False, "stream": False,
               "prompt_cache_key": session, "max_output_tokens": 512, "parallel_tool_calls": False,
               "reasoning": {"effort": "none"},
               "tools": [selected_tool],
               "tool_choice": {"type": "function", "name": selected_tool["name"]} if offer else "none"}
    with post(url + "/v1/responses", payload, args.timeout + 2, headers) as response:
        if response.status != 200:
            raise ValueError(f"{arm} {stage}: Responses HTTP {response.status}")
        provider = response.headers.get("X-Magpie-Provider")
        route_model = response.headers.get("X-Magpie-Model")
        body = json.load(response)
    if body.get("status") != "completed":
        reason = (body.get("incomplete_details") or {}).get("reason")
        raise ValueError(f"{arm} {stage}: provider response status {body.get('status')!r}, reason {reason!r}")
    if not provider or not route_model:
        raise Inconclusive("missing X-Magpie-Provider or X-Magpie-Model route identity")
    if (provider, route_model, body.get("model")) != (args.provider, args.model, args.model):
        raise ValueError(f"{arm} {stage}: observed model or carrier identity changed")
    report = body.get("usage") or {}
    input_tokens = report.get("input_tokens")
    cached_tokens = (report.get("input_tokens_details") or {}).get("cached_tokens")
    stored = snapshot(root, session, request_number, args.timeout)
    emit(pair=pair, arm=arm, stage=stage, provider=provider, model=route_model, input=input_tokens, cached=cached_tokens,
         uncached=input_tokens - cached_tokens if type(input_tokens) is int and type(cached_tokens) is int else None,
         snapshot_input=stored.get("providerInputTokens"), snapshot_cached=stored.get("providerCachedTokens"),
         estimated_fold_saved=stored["foldTokens"])
    if type(input_tokens) is not int or type(cached_tokens) is not int:
        raise Inconclusive(f"{arm} {stage}: missing provider input or cached token report")
    if not 0 <= cached_tokens <= input_tokens or input_tokens <= 0:
        raise ValueError(f"{arm} {stage}: invalid provider token counts")
    if (stored.get("providerInputTokens"), stored.get("providerCachedTokens")) != (input_tokens, cached_tokens):
        raise ValueError(f"{arm} {stage}: stored counters differ from provider report")
    sent = captured.pop(sample)
    if {k: v for k, v in sent.items() if k != "input"} != {k: v for k, v in payload.items() if k != "input"}:
        raise ValueError(f"{arm} {stage}: gateway changed model request or tool settings")
    return sent["input"], stored, (input_tokens, cached_tokens)


def commit(args, url, session, span):
    payload = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
               "params": {"name": "compress", "arguments": {"content": f"{span}\n{SUMMARY}"}}}
    headers = {"X-Foldport-Session": session, "X-Foldport-Profile": "folded"}
    with post(url + "/mcp", payload, args.timeout, headers) as response:
        if response.status != 200:
            raise ValueError(f"commit fold: HTTP {response.status}")
        result = json.load(response).get("result") or {}
    if result.get("isError") or len(result.get("content", [])) != 1:
        raise ValueError("Foldport did not accept the synthetic summary")
    refs = json.loads(result["content"][0]["text"])["refs"]
    if len(refs) != 1 or not refs[0].startswith("fp_"):
        raise ValueError("Foldport did not return one durable fold ref")
    return refs[0]


def run_pair(args, root, config_path, captured, pair):
    arms = ("control", "folded") if pair % 2 else ("folded", "control")
    sessions = {arm: uuid4().hex for arm in arms}
    control = transcript(sessions["control"])
    # Use the same document in both arms and distinct cache keys and early nonces.
    lead = control[0]["content"].replace(sessions["control"], sessions["folded"])
    history = {"control": control, "folded": [{"role": "developer", "content": lead}, *control[1:]]}
    count = dict.fromkeys(arms, 0)
    with gateway(args, root, config_path) as url:
        count["folded"] += 1
        sent, _, _ = measure(args, root, url, captured, sessions["folded"], pair, "folded", "offer",
                             count["folded"], history["folded"], "folded")
        spans = SPAN.findall(sent[-1].get("content", ""))
        if len(spans) != 1 or sent[:-1] != history["folded"]:
            raise ValueError("expected one synthetic fold offer and the original history")
        for arm in arms:
            # Both arms prime the full prefix with the declarations used for measurement.
            count[arm] += 1
            sent, stored, _ = measure(args, root, url, captured, sessions[arm], pair,
                                      arm, "seed", count[arm], history[arm], "control")
            if sent != history[arm] or stored["foldTokens"]:
                raise ValueError(f"{arm}: uncompressed seed was modified")
        ref = commit(args, url, sessions["folded"], spans[0])

    # Reopen the same isolated state and submit the original full history; no folded input is supplied by the client.
    results = {arm: [] for arm in arms}
    last_sent = {arm: None for arm in arms}
    with gateway(args, root, config_path) as url:
        for turn in range(args.stable_turns + 1):
            # Reuse the exact same synthetic call/result pair in both arms.
            call_id = f"call_cacheprobe{turn:04d}"
            call = {"type": "function_call", "id": f"fc_cacheprobe{turn:04d}", "call_id": call_id,
                    "name": LOOKUP["name"], "arguments": "{}", "status": "completed"}
            result = {"type": "function_call_output", "call_id": call_id,
                      "output": f"Synthetic event {turn:04d} recorded. Acknowledge with OK."}
            for arm in arms:
                history[arm].extend((call, result))
                count[arm] += 1
                stage = "first" if turn == 0 else f"stable-{turn}"
                sent, stored, usage = measure(args, root, url, captured, sessions[arm], pair,
                                               arm, stage, count[arm], history[arm], arm)
                if arm == "folded":
                    if len(sent) != len(history[arm]) or sent[:2] != history[arm][:2] or sent[3:] != history[arm][3:]:
                        raise ValueError("folded wire history changed outside the committed slot")
                    folded = sent[2]
                    if ref not in folded.get("content", "") or SUMMARY not in folded["content"] or stored["foldTokens"] <= 0:
                        raise ValueError("committed fold was not replayed or did not appear in the provider-success snapshot")
                elif sent != history[arm] or stored["foldTokens"]:
                    raise ValueError("control history was modified")
                if last_sent[arm] is not None and sent[:-2] != last_sent[arm]:
                    raise ValueError(f"{arm}: previously forwarded items changed during a tool continuation")
                last_sent[arm] = sent
                results[arm].append(usage)
    return results


def uncached(usage):
    total, cached = usage
    return total - cached


def gate(results):
    passing_pairs = 0
    for index, pair in enumerate(results, 1):
        control, folded = pair["control"], pair["folded"]
        stable = list(zip(control[1:], folded[1:]))
        savings = median((left[0] - right[0]) / left[0] for left, right in stable)
        control_stable = median(map(uncached, control[1:]))
        folded_stable = median(map(uncached, folded[1:]))
        folded_first = uncached(folded[0])
        passed = (savings >= 0.20 and control_stable <= 512 and folded_stable <= 512
                  and folded_first - folded_stable >= 1024)
        passing_pairs += passed
        emit(pair=index, passed=passed, median_input_savings=round(savings, 4),
             control_first_uncached=uncached(control[0]), folded_first_uncached=folded_first,
             median_control_stable_uncached=control_stable, median_folded_stable_uncached=folded_stable)
    passed = passing_pairs >= (2 * len(results) + 2) // 3
    emit(status="pass" if passed else "measured-failure", passing_pairs=passing_pairs, total_pairs=len(results))
    return 0 if passed else 1


class ProbeArguments(argparse.ArgumentParser):
    def error(self, message):
        self.print_usage(sys.stderr)
        self.exit(3, f"{self.prog}: error: {message}\n")


def main():
    parser = ProbeArguments(
        description=__doc__,
        epilog="Makes paid requests. At least two thirds of pairs must show at least 20% median input savings, "
               "at most 512 median stable uncached tokens in each arm, and at least 1024 fewer uncached tokens "
               "in the folded arm's stable median than on its first replay. Exit 1 means measured gate failure. "
               "Exit 2 means missing provider counters or identity. Exit 3 means invalid experiment.",
    )
    parser.add_argument("--gateway", required=True, help="path to an already built Foldport binary")
    parser.add_argument("--proxy", required=True, help="Magpie relay base URL with an already configured provider")
    parser.add_argument("--provider", required=True, help="exact expected X-Magpie-Provider")
    parser.add_argument("--model", required=True, help="explicit model, also expected in X-Magpie-Model and response.model")
    parser.add_argument("--pairs", type=int, default=3, help="number of fresh session pairs (default 3)")
    parser.add_argument("--stable-turns", type=int, default=3, help="number of measured continuations after the first (default 3)")
    parser.add_argument("--timeout", type=float, default=45, help="timeout per request and gateway startup in seconds (default 45)")
    parser.add_argument("--run-live", action="store_true", required=True, help="explicitly opt in to paid live requests")
    args = parser.parse_args()
    endpoint = urlsplit(args.proxy)
    if (not isfinite(args.timeout) or min(args.pairs, args.stable_turns, args.timeout) <= 0
            or endpoint.scheme not in {"http", "https"}
            or not endpoint.hostname or endpoint.username or endpoint.password or endpoint.query or endpoint.fragment):
        parser.error("supply positive sample and time controls and a credential-free HTTP(S) proxy URL")
    try:
        args.gateway = str(Path(args.gateway).resolve(strict=True))
        with TemporaryDirectory(prefix="foldport-cache-") as directory, observe_upstream(args) as (upstream, captured):
            config_path = Path(directory) / "config.json"
            config_path.write_bytes(encode(config(upstream)))
            results = []
            for pair in range(1, args.pairs + 1):
                root = Path(directory) / str(pair)
                root.mkdir()
                results.append(run_pair(args, root, config_path, captured, pair))
        return gate(results)
    except Inconclusive as error:
        emit(status="missing-report", reason=str(error))
        return 2
    except (KeyError, OSError, sqlite3.Error, ValueError) as error:
        emit(status="invalid-experiment", reason=str(error))
        return 3


if __name__ == "__main__":
    sys.exit(main())
