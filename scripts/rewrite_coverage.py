#!/usr/bin/env python3
"""Offline rewrite coverage and paired attribution for both benchmark runners."""
import argparse
from collections import Counter, defaultdict
from hashlib import sha256
import json
from pathlib import Path


def input_hash(dataset, rewrites):
    # Both inputs are JSON. A literal NUL cannot occur in a valid JSON file.
    return sha256(dataset + b'\0' + rewrites).hexdigest()


def load_list(path):
    if not path.exists():
        return []
    rows = json.loads(path.read_bytes())
    if not isinstance(rows, list):
        raise ValueError(f'expected a JSON array in {path}')
    return rows


def classify(rows, source, candidate, control):
    # The original text can mean a no-op, a fallback, or the baseline.
    if len(rows) != 1 or not isinstance(candidate, str):
        return 'unknown'
    row = rows[0]
    if row.get('original') != source or row.get('rewritten') != candidate:
        return 'unknown'
    error = row.get('error', '')
    if not isinstance(error, str):
        return 'unknown'
    if control:
        return 'control' if candidate == source and not error else 'unknown'
    if error:
        return 'fallback' if candidate == source else 'unknown'
    if not candidate.strip():
        return 'unknown'
    return 'unchanged' if candidate == source else 'changed'


def valid_scores(rows, fingerprint, size, count):
    # A resumed Python run can have several attempts for the same batch.
    # Go records failed attributions with correct=0 and a nonempty error.
    valid = {}
    for row in rows:
        batch = row.get('batch')
        if type(batch) is not int or not 0 <= batch < count or row.get('error'):
            continue
        truth, answers = row.get('truth'), row.get('answers')
        if not all(isinstance(v, list) and len(v) == size for v in (truth, answers)):
            continue
        if not all(isinstance(a, str) for a in truth + answers):
            continue
        correct = sum(t == a for t, a in zip(truth, answers))
        if type(row.get('correct')) is not int or row['correct'] != correct:
            continue
        if fingerprint and row.get('input_sha256') == fingerprint:
            valid[batch] = correct
    return valid


def score(scores, batches, size):
    correct = sum(scores[i] for i in batches)
    total = size * len(batches)
    return dict(batch_ids=sorted(batches), correct=correct, total=total,
                accuracy=correct / total if total else None)


def report(dataset, strategies, attribution=None, batch_limit=0):
    source = dataset.read_bytes()
    authors = json.loads(source)['authors']
    if not authors or len({a['name'] for a in authors}) != len(authors):
        raise ValueError('expected unique authors')
    count = min(len(a['test']) for a in authors)
    if batch_limit > 0:
        count = min(count, batch_limit)
    records = defaultdict(list)
    for row in load_list(dataset.parent / 'rewrites.json'):
        if type(row.get('index')) is int:
            records[row.get('strategy'), row.get('author'), row['index']].append(row)
    results = defaultdict(list)
    if attribution:
        for row in load_list(attribution):
            results[row.get('strategy')].append(row)

    summaries, scores = {}, {}
    common = set(range(count))
    for strategy in strategies:
        path = dataset.parent / f'rewrites-{strategy}.json'
        raw = path.read_bytes() if path.exists() else None
        materialized = json.loads(raw) if raw else {}
        fingerprint = input_hash(source, raw) if raw else None
        control = strategy == 'original'
        counts, fallback, unknown = Counter(), set(), set()
        for author in authors:
            name = author['name']
            texts = materialized.get(name, [])
            for i, text in enumerate(author['test']):
                candidate = texts[i] if isinstance(texts, list) and i < len(texts) else None
                status = classify(records[strategy, name, i], text, candidate, control)
                counts[status] += 1
                if i < count and status == 'fallback':
                    fallback.add(i)
                if i < count and status == 'unknown':
                    unknown.add(i)
        n = sum(counts.values())
        known = n - counts['unknown']
        ok = counts['changed'] + counts['unchanged']
        summary = {
            'samples': n, 'changed': counts['changed'], 'unchanged': counts['unchanged'],
            'control': counts['control'], 'fallback': counts['fallback'], 'unknown': counts['unknown'],
            'rewrite_coverage': ok / n if known == n and n and not control else None,
            'fallback_batches': sorted(fallback), 'unknown_batches': sorted(unknown),
            'fallback_batch_fraction': len(fallback) / count if count and not unknown and not control else None,
        }
        if attribution:
            eligible = valid_scores(results[strategy], fingerprint, len(authors), count)
            clean = set(eligible) - fallback - unknown
            summary['verified_attribution_batches'] = sorted(eligible)
            summary['clean'] = score(eligible, clean, len(authors))
            scores[strategy] = eligible
            common &= clean
        summaries[strategy] = summary
    for strategy, values in scores.items():
        summaries[strategy]['paired'] = score(values, common, len(authors))
    return dict(batch_count=count, strategies=summaries)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('dataset', type=Path)
    parser.add_argument('--strategies', required=True)
    parser.add_argument('--attribution', type=Path)
    parser.add_argument('--batch-limit', type=int, default=0)
    parser.add_argument('--output', type=Path)
    args = parser.parse_args()
    result = report(args.dataset, args.strategies.split(','), args.attribution, args.batch_limit)
    raw = json.dumps(result, indent=2)
    if args.output:
        args.output.write_text(raw + '\n')
    print(raw)


if __name__ == '__main__':
    main()
