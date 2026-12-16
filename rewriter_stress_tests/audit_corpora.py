"""Audit the five bundled style corpora offline and print aggregate JSON."""
import argparse
from collections import Counter
import hashlib
from itertools import combinations
import json
import math
from pathlib import Path
import re

MODERN = ("modern_balanced", "modern_topic", "topic_disjoint_modern")
NAMES = MODERN + ("translations", "nonfiction")
SPEAKERS = 10
REFERENCE_LIMIT = 10  # scripts/attribute_style.py builds each blob from reference[:10].


def nonblank(value):
    return isinstance(value, str) and bool(value.strip())


def validate(data, name):
    authors = data.get("authors") if isinstance(data, dict) else None
    if not isinstance(authors, list) or len(authors) != SPEAKERS:
        raise ValueError(f"{name}: expected {SPEAKERS} speakers")
    labels = set()
    for index, author in enumerate(authors):
        where = f"{name}: speaker {index}"
        if not isinstance(author, dict) or not nonblank(author.get("name")):
            raise ValueError(f"{where}: missing speaker label")
        if author["name"] in labels:
            raise ValueError(f"{where}: duplicate speaker label")
        labels.add(author["name"])
        if "language" in author and not nonblank(author["language"]):
            raise ValueError(f"{where}: invalid language label")
        for part, size in (("test", 10), ("reference", 15)):
            passages = author.get(part)
            if (not isinstance(passages, list) or len(passages) != size
                    or not all(map(nonblank, passages))):
                raise ValueError(f"{where}: expected {size} nonempty {part} passages")
            if name == "topic_disjoint_modern":
                topics = author.get(part + "_topics")
                if (not isinstance(topics, list) or len(topics) != size
                        or not all(type(t) is int and t > 0 for t in topics)):
                    raise ValueError(f"{where}: expected {size} positive integer {part} topic IDs")
    return authors


def vector(passages, mode):
    counts = Counter()
    for passage in passages:
        text = passage.lower()
        if mode == "char3":
            counts.update(text[i:i + 3] for i in range(len(text) - 2))
        elif mode == "word":
            counts.update(re.findall(r"\w+", text))
        else:
            raise ValueError("Unknown feature mode")
    length = math.sqrt(sum(x * x for x in counts.values()))
    return {key: x / length for key, x in counts.items()}


def credit(scores, candidates, truth):
    top = max(scores[i] for i in candidates)
    winners = [i for i in candidates
               if math.isclose(scores[i], top, rel_tol=1e-9, abs_tol=1e-12)]
    return (1 / len(winners) if truth in winners else 0), len(winners) > 1


def baseline(authors, mode):
    refs = [vector(a["reference"][:REFERENCE_LIMIT], mode) for a in authors]
    langs = [a.get("language") for a in authors]
    credit_all = within = ties = zero = total = 0
    for i, author in enumerate(authors):
        same = [j for j, lang in enumerate(langs) if lang == langs[i]]
        for passage in author["test"]:
            v = vector([passage], mode)
            scores = [sum(val * ref.get(k, 0) for k, val in v.items()) for ref in refs]
            value, tied = credit(scores, range(len(refs)), i)
            credit_all += value
            if all(langs):
                within += credit(scores, same, i)[0]
            ties += tied
            zero += not any(scores)
            total += 1
    return dict(n=total, accuracy=round(credit_all / total, 6), tied=ties,
                all_zero=zero, within_language=round(within / total, 6) if all(langs) else None)


def audit(folder):
    corpora, sets, shared = {}, {}, []
    for name in NAMES:
        raw = (folder / (name + ".json")).read_bytes()
        authors = validate(json.loads(raw), name)
        speakers = {a["name"] for a in authors}
        tests = {t for a in authors for t in a["test"]}
        stored = {t for a in authors for t in a["reference"]}
        active = {t for a in authors for t in a["reference"][:REFERENCE_LIMIT]}
        sets[name] = (speakers, tests, stored, active)
        languages = Counter(a["language"] for a in authors if "language" in a)
        # Every speaker contributes the same test count. Each language group
        # contributes one expected speaker's worth of correct uniform guesses.
        chance = len(languages) / SPEAKERS if sum(languages.values()) == SPEAKERS else None
        overlaps = None
        if name == "topic_disjoint_modern":
            overlaps = sum(len(set(a["test_topics"]) & set(a["reference_topics"]))
                           for a in authors)
        corpora[name] = dict(
            sha256=hashlib.sha256(raw).hexdigest(), unique_test=len(tests),
            unique_reference=len(stored), unique_used_reference=len(active),
            test_reference_overlap=len(tests & stored), test_used_overlap=len(tests & active),
            within_speaker_topic_overlap=overlaps,
            language_counts=dict(languages), language_oracle_chance=chance,
            char3=baseline(authors, "char3"), word=baseline(authors, "word"))
    for left, right in combinations(NAMES, 2):
        a, t, r, used = sets[left]
        b, u, s, other = sets[right]
        shared.append(dict(left=left, right=right, shared_speaker_labels=len(a & b),
                           shared_tests=len(t & u), shared_references=len(r & s),
                           shared_used_references=len(used & other),
                           left_test_in_right_used=len(t & other), right_test_in_left_used=len(u & used)))
    return dict(reference_limit=REFERENCE_LIMIT, uniform_chance=1 / SPEAKERS,
                distinct_modern_labels=len(set.union(*(sets[n][0] for n in MODERN))),
                unique_texts=len(set.union(*(tests | refs for _, tests, refs, _ in sets.values()))),
                corpora=corpora, cross_corpus=shared)


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("data", type=Path, help="rewriter_stress_tests/data directory")
    args = cli.parse_args()
    try:
        report = audit(args.data)
    except (OSError, ValueError) as exc:
        cli.error(str(exc))
    print(json.dumps(report, indent=2, sort_keys=True))
    return int(any(c["test_reference_overlap"] or c["within_speaker_topic_overlap"]
                   for c in report["corpora"].values()))


if __name__ == "__main__":
    raise SystemExit(main())
