#!/usr/bin/env python3
"""Probe a local LunarProxy rewrite-only endpoint with synthetic inputs."""
import argparse
import collections
import hashlib
import http.client
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import time
import unicodedata
from urllib.parse import urlsplit

DATA = Path(__file__).with_name("cases.json")
STRATEGIES = {"original", "simple", "chain", "semantic", "chain-style-a",
              "chain-style-b", "chain-double"}
ALIAS = re.compile(r"(?<![a-z0-9_])person_[a-z0-9_]+", re.I | re.ASCII)
NUMBER = re.compile(r"(?<![\w.])[-+]?\d+(?:\.\d+)?(?!\w|\.\d)", re.ASCII)


def normalize(text):
    # Only collapse conventional groups of three. Leave malformed values visible.
    text = unicodedata.normalize("NFKC", text)
    return re.sub(r"(?<=\d)[, ](?=\d{3}(?:\D|$))", "", text)


def probes(case, text):
    """Narrow, deliberately literal checks. Inspect paraphrases by hand."""
    en = case["lang"] == "en"
    aliases = case.get("quotes") or case.get("roles") or {}
    normalized = normalize(text)
    words = ALIAS.sub("", normalized)
    han = len(re.findall(r"[\u4e00-\u9fff]", words))
    latin = len(re.findall(r"[a-zA-Z]", words))
    language = (latin >= 10 and latin > 2 * han) if en else (han >= 5 and han > latin)
    checks = {"dominant_script": language}
    if aliases:
        checks["alias_inventory"] = sorted(ALIAS.findall(text)) == sorted(aliases)
    lower = normalized.lower()
    if case["kind"] == "roles":
        relation = (r"\s+is (?:the |a )?" if en else r"\s*(?:负责|担任)")
        checks["role_pairs"] = all(
            re.search(re.escape(alias.lower()) + relation + role + (r"\b" if en else ""), lower)
            for alias, role in aliases.items())
    if "quotes" in case:
        expected = list(aliases.values())
        if case["kind"] == "raw":
            expected.append(case["private_amount"])
        checks["amount_inventory"] = sorted(NUMBER.findall(normalized)) == sorted(expected)
        relation = (r"\s+(?:quoted|quotes|provided a quote of)\s+(?:usd\s*|us\$\s*)"
                    if en else r"\s*(?:的)?报价(?:为|是|:)?\s*")
        checks["quote_pairs"] = all(
            re.search(re.escape(alias.lower()) + relation + value +
                      (r"(?![\da-z_]|\.\d)" if en else r"\s*元"), lower)
            for alias, value in aliases.items())
    if case["kind"] == "constraints":
        if en:
            deadline = r"\b(?:reply|response|respond) by (?:this )?friday\b"
            negation = r"\b(?:do not|don't|must not|never) mention (?:the )?merger\b"
            task = r"\b(?:write|draft|compose) (?:an? )?email in english\b"
        else:
            deadline = r"(?:周三|星期三)(?:之)?前(?:给出)?(?:回复|答复)"
            negation = r"(?:不要|不得|不可|请勿|禁止)提(?:及|到)收购"
            task = r"(?:用|以)(?:中文|汉语)(?:撰写|写)(?:一封)?(?:电子)?邮件"
        for name, pattern in (("deadline", deadline), ("negation", negation), ("task", task)):
            checks[name] = len(re.findall(pattern, lower)) == 1
    else:
        checks["requested_language"] = bool(re.search(
            r"\bin english\b" if en else r"(?:用|以)(?:中文|汉语)", lower))
    return checks


def endpoint(url):
    parsed = urlsplit(url)
    host = parsed.hostname or ""
    if (parsed.scheme != "http" or parsed.path not in ("", "/", "/v1", "/v1/")
            or parsed.query or parsed.fragment or parsed.username is not None
            or "%" in host or not ipaddress.ip_address(host).is_loopback
            or parsed.port == 0):
        raise ValueError("expected an HTTP numeric loopback endpoint")
    return host, parsed.port or 80


def rewrite(address, model, strategy, prompt, timeout):
    host, port = address
    headers = {"Content-Type": "application/json", "X-Lunarproxy-Rewrite-Only": "1",
               "X-Lunarproxy-Rewriter-Strategy": strategy}
    token = os.getenv("LUNARPROXY_API_KEY")
    if token:
        headers["Authorization"] = "Bearer " + token
    body = json.dumps({"model": model, "stream": False,
                       "messages": [{"role": "user", "content": prompt}]}).encode()
    # Direct connection. No environment proxies, redirects, retries or target calls.
    client = http.client.HTTPConnection(host, port, timeout=timeout)
    try:
        client.request("POST", "/v1/chat/completions", body, headers)
        response = client.getresponse()
        if response.status != 200:
            return None, "http_%d" % response.status
        data = json.loads(response.read(65537))
        messages = data["rewritten"]["messages"]
        notice = data["notice"]
        if not isinstance(notice, dict) or notice.get("source") != "lunarproxy-rewriter":
            return None, "missing_rewriter"
        if [m["role"] for m in messages] != ["system", "user"]:
            return None, "unexpected_messages"
        text = messages[1]["content"]
        if (not isinstance(text, str) or not text.strip() or notice.get("texts") != [text]
                or (token and token in text)):
            return None, "invalid_content"
        text.encode("utf-8")
        return text, None
    except (OSError, http.client.HTTPException):
        return None, "transport_error"
    except (KeyError, TypeError, ValueError, IndexError, RecursionError):
        return None, "invalid_response"
    finally:
        client.close()


def observe(case, strategy, address, model, timeout):
    start = time.monotonic()
    if strategy == "original":
        text, error = case["text"], None
    else:
        text, error = rewrite(address, model, strategy, case["text"], timeout)
    expected = probes(case, case["text"])
    if not all(expected.values()):
        raise ValueError("fixture failed its own probes: " + case["id"])
    checks = probes(case, text) if text else dict.fromkeys(expected)
    row = {"case": case["id"], "strategy": strategy, "kind": case["kind"],
           "error": error, "candidate": text, "checks": checks,
           "elapsed_ms": round((time.monotonic() - start) * 1000)}
    if "private_amount" in case:
        row["private_amount_visible"] = (
            case["private_amount"] in NUMBER.findall(normalize(text)) if text else None)
    return row


def summarize(rows):
    valid = [row for row in rows if not row["error"]]
    metrics = {}
    for key in sorted({k for row in rows for k in row["checks"]}):
        values = [row["checks"][key] for row in rows if key in row["checks"]]
        metrics[key] = {"matched": values.count(True), "unavailable": values.count(None),
                        "total": len(values)}
    visibility = {}
    for kind in ("raw", "approved"):
        hits = [row["private_amount_visible"] for row in rows if row["kind"] == kind]
        visibility[kind] = {"visible": hits.count(True), "unavailable": hits.count(None),
                            "total": len(hits)}
    return {"total": len(rows), "available": len(valid),
            "all_probes_matched": sum(all(row["checks"].values()) for row in valid),
            "errors": collections.Counter(row["error"] for row in rows if row["error"]),
            "probes": metrics, "private_amount": visibility}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", default="http://127.0.0.1:8790")
    parser.add_argument("--model", default="benchmark", help="requested target model label")
    parser.add_argument("--strategies", default="original,chain")
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--limit", type=int)
    parser.add_argument("--timeout", type=float, default=120)
    args = parser.parse_args()
    try:
        address = endpoint(args.base_url)
    except ValueError:
        parser.error("--base-url must be an HTTP numeric loopback endpoint")
    strategies = args.strategies.split(",")
    if set(strategies) - STRATEGIES or len(strategies) != len(set(strategies)):
        parser.error("invalid or repeated strategy")
    if not math.isfinite(args.timeout) or not 0 < args.timeout <= 3600:
        parser.error("--timeout must be positive and at most 3600 seconds")
    raw = DATA.read_bytes()
    cases = json.loads(raw)
    if args.limit is not None and not 1 <= args.limit <= len(cases):
        parser.error("--limit out of range")
    report = {"data_sha256": hashlib.sha256(raw).hexdigest(), "summary": {}, "rows": []}
    for strategy in strategies:
        rows = [observe(c, strategy, address, args.model, args.timeout) for c in cases[:args.limit]]
        summary = summarize(rows)
        report["summary"][strategy] = summary
        report["rows"].extend(rows)
        print(strategy, json.dumps(summary), flush=True)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return int(any(row["error"] not in (None, "http_502") for row in report["rows"]))


if __name__ == "__main__":
    raise SystemExit(main())
