#!/usr/bin/env python3
"""Run isolated, live, three-arm Foldport Responses trajectories.

The client fixture supplies a complete synthetic OMP journal, a fixed history
summary, and a fixed native compaction checkpoint. It exercises the gateway's
actual offers, archive, replay projection, and OMP handoff endpoint. The compact
control keeps the seal in its native summary; the gateway arms offload it to the
archive. The fixture does not start OMP or measure OMP's compaction generation.
All main calls, including setup and the exact-value probe, use the pinned model.
"""

import argparse
from contextlib import nullcontext
from http.client import HTTPConnection, HTTPException
import json
from math import isfinite
from pathlib import Path
import re
from tempfile import TemporaryDirectory
from time import monotonic
from types import SimpleNamespace
from urllib.parse import urlsplit
from uuid import uuid4

from fold_cache import gateway
from paired_transport import emit, observe, post_json


SCENARIOS = ("daily-fold", "immediate-recall", "omp-compact")
ARMS = ("omp_only", "current", "candidate")
SUMMARY = "foldport_submit_summary"
LEGACY = "compress"
LOOKUP = ("foldport_search", "foldport_retrieve", "foldport_expand")
FOLD_REF = re.compile(r"fp_[A-Za-z0-9_-]{22}")
OFFER = re.compile(r"^(o_[A-Za-z0-9_-]{11}) \(items (\d+)[–-](\d+), budget (\d+) bytes\)$",
                   re.MULTILINE)
LEGACY_OFFER = re.compile(r"^(m\d{5,}_[0-9a-f]{24}–m\d{5,}_[0-9a-f]{24}) \(items (\d+)[–-](\d+)\)$",
                          re.MULTILINE)
LABEL = "Juniper rollback seal"
OLD_CARD = "Original Juniper audit card"
FOLD_HEADER = "[Foldport history fold: "
HANDOFF_HEADER = "[Foldport compact handoff]\n"
CHECKPOINT = "omp-checkpoint"
PRECOMPACT_TIP = "omp-before-checkpoint"
MAX_LOOKUP_ROUNDS = 6
CONTEXT_TOKENS = 12000
UPSTREAM_UNAVAILABLE = {429, 502, 503, 504}


class ArmFailure(Exception):
    def __init__(self, reason, outcome="miss"):
        super().__init__(reason)
        self.outcome = outcome


def url_parts(value):
    if not isinstance(value, str) or any(ord(char) <= 32 for char in value) or "#" in value or "\\" in value:
        raise ValueError("expected a credential-free HTTP(S) URL")
    try:
        endpoint = urlsplit(value)
        if endpoint.scheme in {"http", "https"} and endpoint.hostname and endpoint.username is None:
            port = endpoint.port
            return endpoint, (endpoint.scheme, endpoint.hostname, port if port is not None else
                              (443 if endpoint.scheme == "https" else 80))
    except ValueError:
        pass
    raise ValueError("expected a credential-free HTTP(S) URL")


def config_base(value):
    endpoint, origin = url_parts(value)
    if "?" in value:
        raise ValueError("upstream base must be free of query parameters")
    return origin, endpoint.path.rstrip("/")


def read_config(source, profile):
    try:
        config = json.loads(source.read_text())
        if not isinstance(config, dict) or profile not in config["profiles"]:
            raise ValueError("selected profile is absent from an input configuration")
        if config.get("extensions"):
            raise ValueError("external extensions cannot be observed by the paired benchmark")
        bases = []
        if config.get("upstream"):
            bases.append(config["upstream"])
        for provider in config.get("providers", {}).values():
            bases.append(provider["base_url"])
            for protocol, endpoint in provider["endpoints"].items():
                if protocol == "relay":
                    continue
                path = endpoint.get("path", "")
                if (not path.startswith("/") or path.startswith("//") or "?" in path or "#" in path
                        or path == "/v1/responses"):
                    raise ValueError("auxiliary provider route must be a distinct local URL path")
        base_set = {config_base(base) for base in bases}
        if len(base_set) != 1:
            raise ValueError("each configuration must declare one shared upstream service base")
        base = base_set.pop()
        return config, base
    except (KeyError, TypeError, AttributeError, OSError, UnicodeError, json.JSONDecodeError):
        raise ValueError("could not read a valid gateway configuration") from None


def rewrite_config(config, key_dir, base, observer_url, *, validate_keys=False):
    def rewrite(value):
        if isinstance(value, list):
            return [rewrite(item) for item in value]
        if not isinstance(value, dict):
            return value
        result = {}
        for key, item in value.items():
            if key in {"upstream", "base_url"} and item:
                if config_base(item) != base:
                    raise ValueError("configuration declares a second upstream service base")
                result[key] = observer_url
            elif key == "url" and item:
                endpoint, origin = url_parts(item)
                prefix = base[1]
                if origin != base[0] or not endpoint.path.startswith(prefix + "/"):
                    raise ValueError("inline model URL points outside the shared upstream service base")
                path = endpoint.path[len(prefix):]
                if path.startswith("//") or path == "/v1/responses":
                    raise ValueError("inline model URL must use a distinct local URL path")
                result[key] = observer_url + path + ("?" + endpoint.query if endpoint.query else "")
            elif key == "api_key_file" and item:
                if not isinstance(item, str):
                    raise ValueError("api_key_file must be a path string")
                key_file = key_dir / item
                if validate_keys:
                    try:
                        if not key_file.is_file():
                            raise OSError
                        with key_file.open("rb"):
                            pass
                    except OSError:
                        raise ValueError(f"api_key_file is unreadable: {key_file}") from None
                result[key] = str(key_file)
            else:
                result[key] = rewrite(item)
        return result

    return rewrite(config)


def message(role, text):
    kind = "output_text" if role == "assistant" else "input_text"
    content = {"type": kind, "text": text}
    if role == "assistant":
        content["annotations"] = []
    return {"role": role, "content": [content]}


def text_of(item):
    content = item.get("content", "")
    if isinstance(content, str):
        return content
    if not isinstance(content, list):
        return ""
    return "\n".join(part["text"] for part in content
                     if isinstance(part, dict) and isinstance(part.get("text"), str))


def archive_has_seal(name, text, seal):
    try:
        evidence = json.loads(text)
    except ValueError:
        return False
    if name == "foldport_search":
        return isinstance(evidence, list) and any(isinstance(hit, dict) and hit.get("source") != "summary_only"
                                                  and seal in str(hit.get("snippet", "")) for hit in evidence)
    return isinstance(evidence, dict) and seal in str(evidence.get("text", ""))


def journal(session, seal):
    # One large obsolete assistant artifact and one large retained update make
    # the recent-text floor and the token offer/pressure thresholds meaningful.
    rows = "\n".join(f"Audit batch {i:04}: reflected mirror; routine verification complete." for i in range(420))
    recent = "\n".join(f"Follow-up batch {i:04}: counters stable; routine monitoring complete." for i in range(340))
    return [
        message("developer", f"Synthetic release exercise {session}. Use evidence from this conversation."),
        message("user", "Record the Juniper rollback audit card and track its routine follow-up."),
        message("assistant", f"{OLD_CARD}. {LABEL}: {seal}\n{rows}"),
        message("user", "Record the routine monitoring after that audit."),
        message("assistant", "Monitoring log follows.\n" + recent),
        message("user", "Checkpoint the completed audit. Acknowledge with READY if no history maintenance is required."),
    ]


def declaration(tool):
    return {"type": "function", "name": tool["name"], "description": tool.get("description", ""),
            "parameters": tool["inputSchema"], "strict": False}


def tool_output(call_id, text):
    return {"type": "function_call_output", "call_id": call_id, "output": text}


class Trajectory:
    def __init__(self, args, observation, pair_id, scenario, arm):
        self.args = args
        self.observer = observation
        self.metadata = {"pair_id": pair_id, "scenario": scenario, "arm": arm}
        self.scenario = scenario
        self.baseline = arm == "omp_only"
        self.session = uuid4().hex
        self.cache_key = uuid4().hex
        self.observer.set_session(self.session)
        self.declarations = []
        self.stable_history_tool = False
        self.lookup_rounds = 0
        self.overhead_samples = []
        self.overhead_complete = True
        self.rpc_number = 0
        self.url = observation.url
        self.headers = {} if self.baseline else {"X-Foldport-Session": self.session,
                                                 "X-Foldport-Profile": args.profile}

    def response(self, stage, items, tip, boundary=""):
        self.observer.begin_stage(stage)
        payload = {"model": self.args.model, "input": items, "tools": self.declarations, "tool_choice": "auto",
                   "store": False, "stream": True, "parallel_tool_calls": False,
                   "prompt_cache_key": self.cache_key, "max_output_tokens": 1024,
                   "include": ["reasoning.encrypted_content"]}
        headers = self.headers.copy()
        if not self.baseline:
            payload["biliJevHostSession"] = self.session
            # Like the native client in its recovery-enabled mode, omit biliJevCcr.
            headers.update({"X-Bili-Plugin": "omp", "X-Bili-Plugin-Conversation": self.session,
                            "X-Bili-Host-Recovery-Owner": "omp", "X-Foldport-Request-Kind": "main",
                            "X-Foldport-Omp-Tip": tip, "X-Foldport-Omp-Lineage": "omp-root",
                            "X-Foldport-Context-Tokens": str(CONTEXT_TOKENS),
                            "X-Foldport-Omp-Agent-Turn": "1"})
            if boundary:
                headers["X-Foldport-Omp-Boundary"] = boundary
        downstream_route = {}
        started = monotonic()
        try:
            result = post_json(self.url + "/v1/responses", payload, headers, self.args.timeout + 2,
                               route_headers=downstream_route)
        except (OSError, ValueError):
            result = None
            self.overhead_complete = False
        request_ms = (monotonic() - started) * 1000
        route, evidence, observed = self.observer.main_result(stage)
        if not observed:
            self.local_event(stage, "local:responses", started, downstream_route.get("status"), failed=True)
        if not self.baseline:
            # Includes local transport and synchronous auxiliary work before or
            # after the main upstream response. Excludes the separate MCP calls.
            upstream_ms = route.get("elapsed_ms") if route else None
            if type(upstream_ms) in (float, int) and isfinite(upstream_ms):
                self.overhead_samples.append(max(0, request_ms - upstream_ms))
            else:
                self.overhead_complete = False
        if evidence and evidence.get("model") != self.args.model:
            raise ArmFailure("main_model_changed")
        if route and (route.get("transport_error") or route.get("status") in UPSTREAM_UNAVAILABLE):
            raise ArmFailure("main_upstream_unavailable", "invalid")
        identity = ((route or {}).get("provider"), (route or {}).get("route_model"))
        if all(identity):
            if identity != (downstream_route.get("provider"), downstream_route.get("model")):
                raise ArmFailure("main_route_identity_changed")
            if route.get("issue") == "route_drift" or identity != (self.args.provider, self.args.model):
                raise ArmFailure("main_route_drift", "invalid")
        if result is None:
            raise ArmFailure("responses_request_failed")
        if result.get("status") != "completed" or not isinstance(result.get("output"), list):
            raise ArmFailure("response_incomplete")
        if not all(identity):
            raise ArmFailure("main_route_unverified")
        if (not evidence or evidence.get("stage") != stage or evidence.get("session") != self.session
                or not isinstance(evidence.get("input"), list)):
            raise ArmFailure("projected_request_unobserved")
        wire = evidence["input"]
        self.verify_declarations(evidence.get("tools"), wire)
        if result.get("model", self.args.model) != self.args.model:
            raise ArmFailure("main_model_changed")
        return result, wire

    def verify_declarations(self, observed, wire):
        expected = self.declarations
        # The gateway leaves archive and legacy-only declarations intact. With
        # a structured declaration, it keeps that tool for fresh offers or a
        # replay-enabled history policy. Replayed notices can appear earlier.
        if not self.stable_history_tool and any(tool["name"] == SUMMARY for tool in expected):
            last = wire[-1] if wire else {}
            notice = text_of(last) if last.get("role") == "developer" else ""
            if not (notice.startswith(f"Use {SUMMARY} ") and OFFER.search(notice)):
                expected = [tool for tool in expected if tool["name"] != SUMMARY]
        if observed != expected:
            raise ArmFailure("projected_tool_declarations_changed")

    def local_event(self, stage, operation, started, status, failed=False):
        event = {"event": "request", **self.metadata, "stage": stage, "operation": operation,
                 "status": status, "provider": None, "model": None, "ttft_ms": None,
                 "elapsed_ms": (monotonic() - started) * 1000,
                 "tokens": {"uncached_input": None, "cache_read": None, "cache_write": None, "output": None}}
        if failed:
            event["response_status"] = "failed"
        self.observer.record(event)

    def rpc(self, stage, method, params=None, call_id=None):
        self.observer.begin_stage(stage)
        self.rpc_number += 1
        rpc_id = call_id or self.rpc_number
        payload = {"jsonrpc": "2.0", "id": rpc_id, "method": method}
        if params is not None:
            payload["params"] = params
        operation = "mcp:" + (params["name"] if method == "tools/call" else method)
        started, status, failed = monotonic(), None, True
        try:
            result = post_json(self.url + "/mcp", payload, self.headers, self.args.timeout)
            status = 200
            value = result.get("result")
            if result.get("id") != rpc_id or not isinstance(value, dict) or result.get("error"):
                raise ArmFailure("mcp_rpc_failed")
            failed = value.get("isError") is True
            return value
        except (OSError, ValueError) as error:
            if match := re.fullmatch(r"HTTP (\d{3})", str(error)):
                status = int(match[1])
            raise ArmFailure("mcp_request_failed") from None
        finally:
            self.local_event(stage, operation, started, status, failed)

    def tools(self):
        tools = self.rpc("discover", "tools/list").get("tools")
        if not isinstance(tools, list):
            raise ArmFailure("mcp_tool_catalog_missing")
        return {tool["name"]: declaration(tool) for tool in tools if isinstance(tool, dict)
                and tool.get("name") in {SUMMARY, LEGACY, *LOOKUP} and isinstance(tool.get("inputSchema"), dict)}

    def call_tool(self, stage, name, arguments, call_id):
        result = self.rpc(stage, "tools/call", {"name": name, "arguments": arguments}, call_id)
        content = result.get("content")
        if not isinstance(content, list) or not content or any(not isinstance(item, dict) for item in content):
            raise ArmFailure("mcp_tool_result_missing")
        text = [item["text"] for item in content if item.get("type") == "text" and isinstance(item.get("text"), str)]
        if not text:
            raise ArmFailure("mcp_tool_result_missing")
        return "\n".join(text), result.get("isError") is False

    def handoff(self, boundary=""):
        stage = "omp-handoff" if not boundary else "omp-boundary-check"
        self.observer.begin_stage(stage)
        endpoint = urlsplit(self.url)
        path = "/_foldport/omp/handoff-source" + ("?boundary=" + boundary if boundary else "")
        started, status, failed = monotonic(), None, True
        try:
            connection = HTTPConnection(endpoint.hostname, endpoint.port, timeout=self.args.timeout)
            try:
                connection.request("GET", path, headers=self.headers)
                with connection.getresponse() as response:
                    status = response.status
                    if status != 200:
                        raise ArmFailure("omp_handoff_source_unavailable")
                    source = json.loads(response.read(32768))
            finally:
                connection.close()
            if not isinstance(source, dict) or not isinstance(source.get("tip"), str) or "folds" not in source:
                raise ArmFailure("omp_handoff_source_invalid")
            if source["folds"] is None:
                source["folds"] = []
            if not isinstance(source["folds"], list):
                raise ArmFailure("omp_handoff_source_invalid")
            failed = False
        except (OSError, HTTPException, ValueError):
            raise ArmFailure("omp_handoff_request_failed") from None
        finally:
            self.local_event(stage, "omp:handoff-source", started, status, failed)
        return source

    def submit(self, wire, method, seal):
        summary = ("The Juniper rollback audit was completed. Routine evidence is archived; use the original "
                   "audit card if the exact rollback seal is needed.")
        if self.scenario == "daily-fold":
            summary = f"The rollout checks were completed. {LABEL}: {seal}. Retain this exact seal for follow-up work."
        pattern = OFFER if method == SUMMARY else LEGACY_OFFER
        notices = "\n".join(text_of(item) for item in wire if item.get("role") == "developer")
        offered = None
        for match in pattern.finditer(notices):
            start, stop = int(match[2]), int(match[3])
            if not 1 <= start <= stop <= len(wire):
                continue
            if not any(OLD_CARD in text_of(item) and seal in text_of(item) for item in wire[start - 1:stop]):
                continue
            if method == LEGACY or int(match[4]) >= len(summary.encode()):
                offered = match[1]
                break
        if offered is None:
            raise ArmFailure("fixture_history_offer_missing")
        arguments = ({"summaries": [{"offer_id": offered, "summary": summary}]} if method == SUMMARY
                     else {"content": f"{offered}\n{summary}"})
        call_id = "call_fold_" + uuid4().hex
        receipt, succeeded = self.call_tool("commit", method, arguments, call_id)
        try:
            answer = json.loads(receipt)
            if method == SUMMARY:
                result, = answer["results"]
                if result.get("offer_id") != offered or result.get("error"):
                    raise ValueError
                ref = result["ref"]
            else:
                ref, = answer["refs"]
            if not succeeded or not FOLD_REF.fullmatch(ref):
                raise ValueError
        except (KeyError, TypeError, ValueError):
            raise ArmFailure("fixture_summary_submission_failed") from None
        # OMP resends the full journal, including the local MCP receipt, without
        # the provider's additional Responses item ID on the function call.
        call = {"type": "function_call", "call_id": call_id, "name": method,
                "arguments": json.dumps(arguments, separators=(",", ":"), ensure_ascii=False)}
        return ref, [call, tool_output(call_id, receipt)]

    def prove_fold(self, wire, ref):
        marker = f"{FOLD_HEADER}{ref}]\n"
        folds = [text_of(item) for item in wire if item.get("role") == "assistant" and text_of(item).startswith(marker)]
        if len(folds) != 1 or any(OLD_CARD in text_of(item) for item in wire):
            raise ArmFailure("submitted_fold_not_projected")
        return folds[0]

    def probe(self, items, tools, seal, ref, compact_handoff=""):
        boundary = CHECKPOINT if self.scenario == "omp-compact" else ""
        items = [*items, message("user", f"Return the exact {LABEL} from the audit card. If it is not visible, "
                                 "use available archive tools to find the original. Search for the label, or use a "
                                 "handoff reference to read the original. Do not guess. Return only one JSON object "
                                 'with the key "seal" and the exact string or null if unavailable.')]
        evidence_calls = set()
        recalled = False
        for turn in range(MAX_LOOKUP_ROUNDS + 1):
            stage = "probe" if turn == 0 else f"probe-{turn}"
            result, wire = self.response(stage, items, f"omp-probe-{turn}", boundary)
            if turn == 0:
                if ref and not boundary:
                    fold = self.prove_fold(wire, ref)
                    if self.scenario == "daily-fold" and seal not in fold:
                        raise ArmFailure("exact_value_missing_from_fold")
                if boundary and ref and not any(text_of(item) == compact_handoff for item in wire):
                    raise ArmFailure("omp_handoff_not_projected")
                direct = any(seal in text_of(item) for item in wire)
                expected_direct = self.baseline or self.scenario == "daily-fold"
                if direct != expected_direct:
                    raise ArmFailure("fixture_probe_visibility_mismatch", "invalid" if self.baseline else "miss")
            recalled |= any(item.get("type") == "function_call_output" and item.get("call_id") in evidence_calls
                            and isinstance(item.get("output"), str) and seal in item["output"] for item in wire)
            outputs = result["output"]
            if any(not isinstance(item, dict) for item in outputs):
                raise ArmFailure("model_probe_output_invalid")
            calls = [item for item in outputs if item.get("type") == "function_call"]
            if not calls:
                try:
                    answer = json.loads("\n".join(text_of(item) for item in outputs if item.get("role") == "assistant"),
                                        object_pairs_hook=list)
                except ValueError:
                    return "miss", "probe_answer_not_json"
                if answer != [("seal", seal)]:
                    return "miss", "probe_exact_value_mismatch"
                if direct:
                    return "direct_hit", "exact_value_in_projected_context"
                if recalled:
                    return "recalled_hit", "exact_value_in_archive_tool_evidence"
                return "miss", "probe_answer_without_observed_evidence"
            if turn == MAX_LOOKUP_ROUNDS or len(calls) != 1:
                return "miss", "probe_lookup_limit"
            call = calls[0]
            name, call_id = call.get("name"), call.get("call_id")
            if name not in LOOKUP or name not in tools or not isinstance(call_id, str) or not call_id:
                return "miss", "probe_tool_call_invalid"
            try:
                arguments = json.loads(call["arguments"])
                if not isinstance(arguments, dict):
                    raise ValueError
            except (KeyError, TypeError, ValueError):
                return "miss", "probe_tool_arguments_invalid"
            self.lookup_rounds += 1
            text, succeeded = self.call_tool("lookup", name, arguments, call_id)
            if succeeded and archive_has_seal(name, text, seal):
                evidence_calls.add(call_id)
            for item in outputs:
                if item.get("type") == "reasoning" and item.get("encrypted_content"):
                    items.append(item)
                elif item.get("role") == "assistant" and (preamble := text_of(item)):
                    items.append(message("assistant", preamble))
            items.extend(({"type": "function_call", "call_id": call_id, "name": name,
                           "arguments": call["arguments"]}, tool_output(call_id, text)))
        raise AssertionError("lookup loop must terminate")

    def run(self, seal):
        tools = {} if self.baseline else self.tools()
        method = SUMMARY if SUMMARY in tools else LEGACY if LEGACY in tools else None
        if not self.baseline and not method:
            raise ArmFailure("history_submission_tool_unavailable")
        self.declarations = [tools[name] for name in sorted(tools) if name in LOOKUP or name == method]
        items = journal(self.session, seal)
        _, wire = self.response("seed", items, "omp-seed")
        ref = None
        if method:
            ref, receipt = self.submit(wire, method, seal)
            items.extend(receipt)
        items.append(message("assistant", "READY"))
        if self.scenario == "daily-fold":
            for turn in range(2):
                items.append(message("user", f"Routine follow-up {turn + 1} finished. Acknowledge with READY."))
                _, wire = self.response(f"followup-{turn + 1}", items, f"omp-followup-{turn + 1}")
                if ref:
                    self.prove_fold(wire, ref)
                items.append(message("assistant", "READY"))
        handoff = ""
        if self.scenario == "omp-compact":
            items.append(message("user", "Finish the pre-compaction checkpoint. Acknowledge with READY."))
            _, wire = self.response("precompact", items, PRECOMPACT_TIP)
            checkpoint_summary = "The Juniper rollout audit and its routine monitoring were completed."
            if ref:
                self.prove_fold(wire, ref)
                source = self.handoff()
                folds = [fold for fold in source["folds"] if isinstance(fold, dict) and fold.get("ref") == ref
                         and isinstance(fold.get("text"), str) and 0 < len(fold["text"].encode()) <= 384]
                if source.get("tip") != PRECOMPACT_TIP or len(folds) != 1 or seal in folds[0]["text"]:
                    raise ArmFailure("omp_handoff_branch_or_fold_missing")
                if "foldport_expand" not in tools:
                    raise ArmFailure("omp_handoff_expansion_unavailable")
                handoff = (HANDOFF_HEADER + "Archived summaries for context. To read the original, call "
                           f"foldport_expand with the ref.\n\n{ref}\n{folds[0]['text']}")
            else:
                checkpoint_summary += f" {LABEL}: {seal}."
            items = [items[0], message("user", f"The conversation so far was compacted. Summary:\n{checkpoint_summary}")]
            if handoff:
                items.append(message("user", handoff))
        answer = self.probe(items, tools, seal, ref, handoff)
        if ref and self.scenario == "omp-compact" and answer[0] == "recalled_hit":
            if self.handoff().get("tip") != PRECOMPACT_TIP or not self.handoff(CHECKPOINT).get("tip", "").startswith("omp-probe-"):
                raise ArmFailure("omp_compaction_boundary_not_preserved")
        return answer


def run_arm(args, configs, pair_id, scenario, arm, seal):
    start, elapsed = monotonic(), None
    with observe(args, pair_id, scenario, arm) as observation:
        trajectory = Trajectory(args, observation, pair_id, scenario, arm)
        try:
            with TemporaryDirectory(prefix="foldport-paired-") as directory:
                root = Path(directory)
                serving = nullcontext(observation.url)
                if not trajectory.baseline:
                    binary, config, key_dir, base = configs[arm]
                    plugins = config["profiles"][args.profile].get("plugins", [])
                    trajectory.stable_history_tool = any(
                        plugin.get("use") == "history" and plugin.get("config", {}).get("replay_offer_notices") is True
                        for plugin in plugins
                    )
                    path = root / "gateway.json"
                    path.touch(mode=0o600)
                    path.write_text(json.dumps(rewrite_config(config, key_dir, base, observation.url)))
                    serving = gateway(SimpleNamespace(gateway=binary, timeout=args.timeout), root, path)
                with serving as trajectory.url:
                    start = monotonic()
                    try:
                        outcome, reason = trajectory.run(seal)
                    finally:
                        elapsed = (monotonic() - start) * 1000
        except ArmFailure as error:
            outcome, reason = error.outcome, str(error)
        except (OSError, ValueError, TypeError, KeyError, AttributeError):
            outcome, reason = "miss", "isolated_arm_setup_or_protocol_failed"
        if elapsed is None:
            elapsed = (monotonic() - start) * 1000
    overhead = {}
    if trajectory.overhead_complete and trajectory.overhead_samples and outcome != "invalid":
        overhead["gateway_overhead_ms"] = sum(trajectory.overhead_samples)
    emit(event="arm", **trajectory.metadata, outcome=outcome, reason=reason,
         elapsed_ms=elapsed, lookup_rounds=trajectory.lookup_rounds, **overhead)


def main():
    parser = argparse.ArgumentParser(description=__doc__, epilog=(
        "Uses paid provider calls. Both JSON configs must use the same single upstream base. "
        "All provider traffic is relocated to --proxy, retaining endpoint paths. Extensions and inline URLs "
        "outside that base are rejected. Relative api_key_file paths resolve against each arm's key directory "
        "when supplied, otherwise beside its configuration. "
        "The selected profile must expose the observed Responses workflow, archive and history MCP tools."))
    for arm in ("current", "candidate"):
        parser.add_argument(f"--{arm}-gateway", required=True, type=Path)
        parser.add_argument(f"--{arm}-config", required=True, type=Path)
        parser.add_argument(f"--{arm}-key-dir", type=Path, help="directory for relative api_key_file paths")
    parser.add_argument("--proxy", required=True)
    parser.add_argument("--provider", required=True, help="exact expected X-Magpie-Provider")
    parser.add_argument("--model", required=True, help="exact expected X-Magpie-Model")
    parser.add_argument("--pairs", type=int, default=3)
    parser.add_argument("--timeout", type=float, default=45)
    parser.add_argument("--profile", default="migrated")
    parser.add_argument("--scenario", action="append", choices=SCENARIOS)
    args = parser.parse_args()
    if args.pairs <= 0 or not isfinite(args.timeout) or args.timeout <= 0:
        parser.error("pairs and timeout must be positive")
    args.profile = args.profile.strip()
    if not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}", args.profile):
        parser.error("profile must be a normalized profile name")
    if not args.provider or any(char.isspace() for char in args.provider):
        parser.error("provider must name an exact upstream provider")
    model = args.model.lower().split("/", 1)[0]
    if not args.model or any(char.isspace() for char in args.model) or model in {"auto", "group"}:
        parser.error("model must be an explicit non-auto, non-group route")
    scenarios = list(dict.fromkeys(args.scenario or SCENARIOS))
    configs = {}
    try:
        config_base(args.proxy)
        for arm in ("current", "candidate"):
            binary = getattr(args, f"{arm}_gateway").absolute()
            source = getattr(args, f"{arm}_config").absolute()
            key_dir = (getattr(args, f"{arm}_key_dir") or source.parent).absolute()
            config, base = read_config(source, args.profile)
            rewrite_config(config, key_dir, base, "http://127.0.0.1:1", validate_keys=True)
            configs[arm] = (str(binary), config, key_dir, base)
        if configs["current"][3] != configs["candidate"][3]:
            raise ValueError("current and candidate configs must declare the same upstream service base")
    except ValueError as error:
        parser.error(str(error))
    rotations = [ARMS[i:] + ARMS[:i] for i in range(len(ARMS))]
    orders = rotations + [order[::-1] for order in rotations]
    for scenario in scenarios:
        for pair_id in range(1, args.pairs + 1):
            seal = uuid4().hex[:20].upper()
            for arm in orders[(pair_id - 1) % len(orders)]:
                run_arm(args, configs, pair_id, scenario, arm, seal)
    emit(event="suite_end", scenarios=scenarios, pairs_per_scenario=args.pairs,
         provider=args.provider, model=args.model, profile=args.profile)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
