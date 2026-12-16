"""Offline regression tests for the corpus controls."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

if __package__:
    from . import audit_corpora as controls
else:
    import audit_corpora as controls


def fixture(prefix):
    return dict(authors=[
        dict(name=f"speaker {i}", language="a" if i < 8 else "b",
             test_topics=[1] * 10, reference_topics=[2] * 15,
             test=[f"{prefix} test {i} {j}" for j in range(10)],
             reference=[f"{prefix} ref {i} {j}" for j in range(15)])
        for i in range(10)
    ])


class AuditTest(unittest.TestCase):
    def test_ties_are_order_independent(self):
        self.assertEqual(controls.credit([1, 1, 0], [0, 1, 2], 1), (0.5, True))
        self.assertEqual(controls.credit([1, 1, 0], [1, 0, 2], 0), (0.5, True))
        self.assertEqual(controls.credit([1, 1, 0], [0, 1, 2], 2), (0, True))
        self.assertEqual(controls.credit([0, 1e-13], [0, 1], 0), (0.5, True))

    def test_no_signal_and_partial_language(self):
        rows = [dict(test=["..."], reference=["abc"], language="a"),
                dict(test=["?"], reference=["def"])]
        for mode in ("word", "char3"):
            result = controls.baseline(rows, mode)
            self.assertEqual(result["all_zero"], 2)
            self.assertEqual(result["tied"], 2)
            self.assertEqual(result["accuracy"], 0.5)
            self.assertIsNone(result["within_language"])

    def test_features_do_not_cross_passage_boundaries(self):
        self.assertEqual(controls.vector(["AB", "CDE"], "char3"), {"cde": 1})
        self.assertEqual(controls.vector(["Été", "Été!"], "word"), {"été": 1})

    def test_unused_references_and_language(self):
        rows = [dict(test=["blue"], reference=["red"] * 10 + ["blue"] * 5, language="a"),
                dict(test=["red"], reference=["blue"] * 10 + ["red"] * 5, language="b")]
        for mode in ("char3", "word"):
            result = controls.baseline(rows, mode)
            self.assertEqual(result["accuracy"], 0)
            self.assertEqual(result["within_language"], 1)

    def test_invalid_shape_and_metadata(self):
        for key, value in (("test", "0123456789"), ("test", [" "] * 10),
                           ("reference", ["a"] * 14), ("name", "speaker 1"),
                           ("name", " "), ("language", 7), ("test_topics", [1]),
                           ("test_topics", [True] * 10), ("reference_topics", ["2"] * 15)):
            with self.subTest(key=key, value=value):
                data = fixture("example")
                data["authors"][0][key] = value
                with self.assertRaises(ValueError):
                    controls.validate(data, "topic_disjoint_modern")

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.data = {name: fixture(name) for name in controls.NAMES}

    def run_cli(self, status):
        for name, data in self.data.items():
            (self.root / (name + ".json")).write_text(json.dumps(data), encoding="utf-8")
        proc = subprocess.run([sys.executable, controls.__file__, str(self.root)],
                              capture_output=True, text=True)
        self.assertEqual(proc.returncode, status, proc.stderr)
        self.assertNotIn("speaker 0", proc.stdout + proc.stderr)
        self.assertNotIn("modern_balanced test", proc.stdout + proc.stderr)
        return json.loads(proc.stdout) if proc.stdout else None

    def test_cross_corpus_reuse_is_informational(self):
        left = self.data["modern_balanced"]["authors"]
        right = self.data["modern_topic"]["authors"]
        right[0]["reference"][9] = left[1]["test"][0]
        left[0]["reference"][10] = right[1]["test"][0]
        del left[0]["language"]
        report = self.run_cli(0)
        self.assertEqual(report["distinct_modern_labels"], 10)
        self.assertEqual(report["unique_texts"], 1248)
        self.assertEqual(len(report["cross_corpus"]), 10)
        pair = report["cross_corpus"][0]
        self.assertEqual(pair["left_test_in_right_used"], 1)
        self.assertEqual(pair["right_test_in_left_used"], 0)
        self.assertIsNone(report["corpora"]["modern_balanced"]["language_oracle_chance"])
        self.assertEqual(report["corpora"]["modern_topic"]["language_oracle_chance"], 0.2)

    def test_cross_speaker_leak_even_in_unused_references(self):
        rows = self.data["modern_topic"]["authors"]
        rows[0]["reference"][14] = rows[1]["test"][0]
        result = self.run_cli(1)["corpora"]["modern_topic"]
        self.assertEqual(result["test_reference_overlap"], 1)
        self.assertEqual(result["test_used_overlap"], 0)

    def test_disjoint_topic_violation_without_text_overlap(self):
        name = "topic_disjoint_modern"
        self.data[name]["authors"][0]["reference_topics"][:2] = [1, 1]
        self.assertEqual(self.run_cli(1)["corpora"][name]["within_speaker_topic_overlap"], 1)

    def test_invalid_input_has_no_partial_report(self):
        del self.data["nonfiction"]["authors"][4]["test"]
        self.assertIsNone(self.run_cli(2))
