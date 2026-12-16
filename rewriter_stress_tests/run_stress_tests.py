#!/usr/bin/env python3
"""Run the rewriter stress tests on one or more dataset JSON files.

Each dataset uses the schema produced by the fetch_*.py scripts:
{"authors": [{"name", "language", "test": [...], "reference": [...]}, ...]}.
Results are written to OUT/<dataset-stem>/ with per-strategy rewrite files,
attribution.json, attribution.summary.json, and rewrite-coverage.json.
"""
import argparse
import os
import shutil
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
DATA = HERE / "data"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("datasets", nargs="*", type=Path, help="dataset JSON files (default: bundled data/*.json)")
    parser.add_argument("--out", type=Path, default=HERE / "out", help="output directory")
    parser.add_argument("--rewriter-url", default=os.environ.get("REWRITER_URL", "http://127.0.0.1:8012"))
    parser.add_argument("--rewriter-model", default=os.environ.get("REWRITER_MODEL", "current"))
    parser.add_argument("--attacker-url", default=os.environ.get("ATTRIBUTION_URL", "http://127.0.0.1:8790/v1/chat/completions"))
    parser.add_argument("--attacker-model", default=os.environ.get("ATTRIBUTION_MODEL", "openai/gpt-6.2-astra-pro"))
    parser.add_argument("--strategies", default="original,simple,chain,chain-style-a,chain-style-b,chain-double")
    parser.add_argument("--concurrency", type=int, default=2)
    parser.add_argument("--batch-limit", type=int, default=0, help="limit attribution batches per strategy (0 = all)")
    parser.add_argument("--skip-attribution", action="store_true")
    parser.add_argument("--thinking", action="store_true", help="let the local rewriter use thinking mode (slower)")
    parser.add_argument("--attacker-thinking", action="store_true", help="let a local attacker use thinking mode")
    parser.add_argument("--go", default=os.environ.get("GO", "go"), help="Go binary")
    args = parser.parse_args()

    datasets = args.datasets or sorted(DATA.glob("*.json"))
    if not datasets:
        parser.error("no dataset files found")
    args.out.mkdir(parents=True, exist_ok=True)
    for dataset in datasets:
        if not dataset.exists():
            parser.error(f"dataset not found: {dataset}")
        name = dataset.stem
        work = (args.out / name).resolve()
        work.mkdir(parents=True, exist_ok=True)
        local_dataset = work / "dataset.json"
        shutil.copy2(dataset, local_dataset)
        print(f"\n=== {name}: rewrites ===", flush=True)
        env = os.environ.copy()
        env.update({
            "STYLE_BENCH_DATASET": str(local_dataset),
            "REWRITER_URL": args.rewriter_url,
            "REWRITER_MODEL": args.rewriter_model,
            "STYLE_BENCH_CONCURRENCY": str(max(1, args.concurrency)),
            "STYLE_BENCH_STRATEGIES": args.strategies,
            "STYLE_BENCH_SKIP_ATTRIBUTION": "1",
        })
        if args.thinking:
            env.pop("LUNARPROXY_REWRITER_NO_THINKING", None)
        else:
            env["LUNARPROXY_REWRITER_NO_THINKING"] = "1"
        result = subprocess.run(
            [args.go, "test", "-count=1", "-run", "TestStyleBenchmark", "-v", "-timeout", "58m", "./..."],
            cwd=ROOT,
            env=env,
        )
        if result.returncode != 0:
            raise SystemExit(f"rewrite benchmark failed for {dataset}")
        coverage = [
            sys.executable, str(ROOT / "scripts" / "rewrite_coverage.py"), str(local_dataset),
            "--strategies", args.strategies, "--batch-limit", str(args.batch_limit),
            "--output", str(work / "rewrite-coverage.json"),
        ]
        if args.skip_attribution:
            subprocess.run(coverage, check=True)
            continue
        print(f"\n=== {name}: attribution ===", flush=True)
        env = os.environ.copy()
        env.update({
            "ATTRIBUTION_URL": args.attacker_url,
            "ATTRIBUTION_MODEL": args.attacker_model,
            "ATTRIBUTION_STRATEGIES": args.strategies,
            "ATTRIBUTION_BATCH_LIMIT": str(args.batch_limit),
        })
        local_attacker = "127.0.0.1:8012" in args.attacker_url or "localhost:8012" in args.attacker_url
        if local_attacker and not args.attacker_thinking:
            env["ATTRIBUTION_NO_THINKING"] = "1"
        else:
            env.pop("ATTRIBUTION_NO_THINKING", None)
        result = subprocess.run(
            [sys.executable, str(ROOT / "scripts" / "attribute_style.py"), str(local_dataset), str(work / "attribution.json")],
            cwd=ROOT,
            env=env,
        )
        if result.returncode != 0:
            raise SystemExit(f"attribution failed for {dataset}")
        subprocess.run([*coverage, "--attribution", str(work / "attribution.json")], check=True)
        summary = work / "attribution.summary.json"
        if summary.exists():
            print(f"--- {name} summary ---")
            print(summary.read_text())


if __name__ == "__main__":
    main()
