"""Offline regression tests. Do not launch services or load model weights."""
import json
import os
import unittest
from unittest.mock import patch

import run


CASES = {c["id"]: c for c in json.loads(run.DATA.read_bytes())}


class FidelityTests(unittest.TestCase):
    def test_control_is_offline_and_distinguishes_the_two_inputs(self):
        with patch.object(run, "rewrite", side_effect=AssertionError):
            rows = [run.observe(c, "original", None, "", 1) for c in CASES.values()]
        summary = run.summarize(rows)
        self.assertEqual(len(rows), 8)
        self.assertEqual(summary["all_probes_matched"], 8)
        self.assertEqual(summary["private_amount"]["raw"]["visible"], 2)
        self.assertEqual(summary["private_amount"]["approved"]["visible"], 0)

    def test_alias_case_duplicates_unknown_and_prefixes(self):
        case = CASES["zh-roles"]
        for alias in ("Person_W4a8", "Person_W4A8 Person_W4A8",
                      "Person_W4A8 Person_Q4G6", "Person_W4A8L", "XPerson_W4A8", ""):
            with self.subTest(alias=alias):
                text = case["text"].replace("Person_W4A8", alias)
                self.assertFalse(run.probes(case, text)["alias_inventory"])

    def test_swaps_cannot_pass_on_inventory_alone(self):
        for key, first, second, metric in [
            ("zh-roles", "记录", "主持", "role_pairs"),
            ("en-roles", "reviewer", "approver", "role_pairs"),
            ("en-approved", "12,400", "13,200", "quote_pairs"),
            ("zh-raw", "27,600", "31,200", "quote_pairs"),
        ]:
            with self.subTest(key=key):
                case = CASES[key]
                text = case["text"].replace(first, "TEMP").replace(second, first).replace("TEMP", second)
                probes = run.probes(case, text)
                self.assertTrue(probes["alias_inventory"])
                self.assertFalse(probes[metric])

    def test_numbers(self):
        case = CASES["en-raw"]
        for amount in ("12400", "12,400", "１２，４００", "12 400"):
            self.assertTrue(all(run.probes(case, case["text"].replace("12,400", amount)).values()))
        for amount in ("12400.5", "124000", "124,00", "-12400", "12400 12400"):
            self.assertFalse(run.probes(case, case["text"].replace("12,400", amount))["amount_inventory"])

    def test_deadline_negation_and_language(self):
        for key, old, new, metric in [
            ("en-constraints", "Do not", "Do", "negation"),
            ("zh-constraints", "不要", "请", "negation"),
            ("zh-constraints", "前", "后", "deadline"),
            ("en-constraints", "by Friday", "after Friday", "deadline"),
            ("en-roles", "in English", "in Japanese", "requested_language"),
            ("zh-constraints", "中文", "英文", "task"),
        ]:
            case = CASES[key]
            self.assertFalse(run.probes(case, case["text"].replace(old, new))[metric])
        self.assertFalse(run.probes(CASES["en-roles"], CASES["zh-roles"]["text"])["dominant_script"])

    def test_only_numeric_loopback(self):
        self.assertEqual(run.endpoint("http://[::1]:8009/v1"), ("::1", 8009))
        self.assertEqual(run.endpoint("http://127.0.0.1:8790"), ("127.0.0.1", 8790))
        for url in ("http://localhost", "https://example.org", "http://192.0.2.9",
                    "http://a:token@127.0.0.1", "http://127.0.0.1/?query=1",
                    "http://127.0.0.1/not-the-proxy", "http://127.0.0.1:0"):
            with self.assertRaises(ValueError):
                run.endpoint(url)

    def request(self, status, payload):
        case = CASES["en-approved"]
        with patch.dict(os.environ, {"LUNARPROXY_API_KEY": "test-only-key"}), \
             patch("http.client.HTTPConnection") as ctor:
            client = ctor.return_value
            response = client.getresponse.return_value
            response.status = status
            response.read.return_value = json.dumps(payload).encode()
            row = run.observe(case, "chain", ("127.0.0.1", 8790), "test", 10)
            client.request.assert_called_once()
            method, path, body, headers = client.request.call_args.args
            self.assertEqual((method, path), ("POST", "/v1/chat/completions"))
            self.assertEqual(headers["X-Lunarproxy-Rewrite-Only"], "1")
            self.assertEqual(headers["X-Lunarproxy-Rewriter-Strategy"], "chain")
            self.assertEqual(headers["Authorization"], "Bearer test-only-key")
            self.assertEqual(json.loads(body)["messages"], [{"role": "user", "content": case["text"]}])
            self.assertNotIn("test-only-key", json.dumps(row))
            return row

    def envelope(self, text):
        return {"notice": {"source": "lunarproxy-rewriter", "texts": [text]},
                "rewritten": {"messages": [{"role": "system", "content": "test"},
                                           {"role": "user", "content": text}]}}

    def test_noop_with_notice_is_valid_but_disabled_rewriter_is_unavailable(self):
        payload = self.envelope(CASES["en-approved"]["text"])
        self.assertTrue(all(self.request(200, payload)["checks"].values()))
        payload["notice"] = None
        self.assertEqual(self.request(200, payload)["error"], "missing_rewriter")

    def test_failed_rewrite_never_counts_as_absence(self):
        rows = [self.request(502, {"detail": "test-only-key"}),
                self.request(302, {}), self.request(200, {"choices": []}),
                self.request(200, self.envelope("test-only-key")),
                self.request(200, self.envelope("Unexpected amount 14,950."))]
        summary = run.summarize(rows)
        self.assertEqual(summary["total"], 5)
        self.assertEqual(summary["available"], 1)
        self.assertEqual(summary["all_probes_matched"], 0)
        self.assertEqual(summary["probes"]["quote_pairs"]["unavailable"], 4)
        self.assertEqual(summary["private_amount"]["approved"],
                         {"visible": 1, "total": 5, "unavailable": 4})


if __name__ == "__main__":
    unittest.main()
