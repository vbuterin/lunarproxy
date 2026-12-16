# Rewriter stress tests

This directory contains the corpora, runner, and saved results used to evaluate
lunarproxy's prompt-rewriting strategies. The goal is to measure whether a
rewrite hides **authorial style**, not whether it preserves meaning (it must
also do that) or hides the topic (it does not).

## Layout

- `run_stress_tests.py` — runs rewrites and attribution for one or more dataset
  files. Results go to `out/<dataset>/`.
- `data/` — the five input corpora used during development:
  - `nonfiction.json` — 10 authors, 100 test passages, 15 reference passages
    per author.
  - `modern_balanced.json` — HN commenters and Stack Overflow answerers, two
    speakers per language (en, pt, es, ja).
  - `modern_topic.json` — two Stack Overflow answerers per language, all
    answering Python-tagged questions.
  - `topic_disjoint_modern.json` — HN comments split by story and Stack
    Overflow answers split by question, so a speaker's test quotes and
    reference blob never share a story/question. Includes `test_topics` and
    `reference_topics` metadata.
  - `translations.json` — ten English translations of the same verse ranges.
    This is the content-controlled corpus: every batch contains the same
    passage in ten styles.
- `results/` — compact summaries of the runs described below, plus
  `top-tells.json` from the astra tell analysis. Raw per-batch outputs remain
  in the original `/tmp/stylebench*` directories on the development machine.

## Running

Requirements: Go (for the opt-in `TestStyleBenchmark`), Python 3, a local
rewriter endpoint, and optionally a lunarproxy/astra endpoint for the attacker.

```sh
cd lunarproxy
export PATH=/path/to/go/bin:$PATH

# Rewrite-only smoke test on the bundled corpora.
./rewriter_stress_tests/run_stress_tests.py --skip-attribution

# Full run with the local rewriter and local Qwen4 attacker.
./rewriter_stress_tests/run_stress_tests.py \
  --rewriter-url http://127.0.0.1:8012 --rewriter-model current \
  --attacker-url http://127.0.0.1:8012/v1/chat/completions \
  --attacker-model current

# Use astra through a Tor-backed lunarproxy profile for the attacker.
./rewriter_stress_tests/run_stress_tests.py \
  --rewriter-url http://127.0.0.1:8012 --rewriter-model current \
  --attacker-url http://127.0.0.1:8802/v1/chat/completions \
  --attacker-model openai/gpt-6.2-astra-pro

# One corpus, selected strategies, limited attribution batches.
./rewriter_stress_tests/run_stress_tests.py data/translations.json \
  --strategies original,simple,chain,chain-style-a \
  --batch-limit 5
```

By default the runner uses the local rewriter's non-thinking mode for
throughput. Pass `--thinking` to let the rewriter use its full reasoning mode;
pass `--attacker-thinking` for a local reasoning attacker. Results are written
to `out/<dataset>/` with `rewrites-*.json`, `attribution.json`, and
`attribution.summary.json`.

The attribution task assigns each speaker a fake name and a reference blob of
ten passages. The attacker sees all blobs and assigns each rewritten quote to
one pseudonym. This tests style matching rather than famous-name recall. The
`original` strategy is the no-rewrite control.

## Rewrite coverage and paired comparisons

When a rewrite fails, the benchmark fills that slot with the source passage.
That keeps the attribution task intact but can mix original and rewritten
passages. The runner keeps the historical scores and writes a separate
`rewrite-coverage.json`. The report contains counts and batch IDs only.

- `rewrite_coverage` counts successful changed and unchanged passages over all
  test passages. `fallback` counts errors filled with source text.
  The `original` control has no rewrite rate.
- `fallback_batch_fraction` counts batches containing at least one such error
  over the selected batches. The batch limit affects this fraction and
  attribution, while passage counts cover the entire corpus.
- `clean` scores batches with valid attribution and no fallback or unknown
  passage. One fallback excludes the entire batch because the attacker sees
  all quotes together. `paired` uses the intersection of clean batch IDs
  across every selected strategy. Each score includes its quote denominator.
  Empty comparisons have null accuracy. Rewrite-only runs omit both scores.

The scorer checks the per-strategy files against `rewrites.json`. Missing,
duplicate or conflicting records count as unknown and make the corresponding
coverage rate null. New Go and Python attribution rows include a digest of
the dataset and strategy file. The scorer uses the last valid matching
attempt per batch. Older or mismatched checkpoints keep their historical
scores but cannot enter clean comparisons. Use a fresh output directory
for each model or configuration. The digest checks files, not model identity.

To score an existing run offline, including direct Go output, specify the
dataset beside the rewrite files and the strategies to compare. Omit
`--attribution` for coverage only. Direct Go attribution uses at most ten
batches.

```sh
python3 scripts/rewrite_coverage.py /path/to/dataset.json \
  --strategies original,simple,chain --batch-limit 10 \
  --attribution /path/to/attribution.json
python3 -m unittest discover -s scripts -p 'test_rewrite_coverage.py'
```

## Results

All local-attacker runs below used Qwen4 `current` with thinking disabled so
it would emit JSON reliably. Astra runs used
`openai/gpt-6.2-astra-pro` through a Tor-backed lunarproxy profile.

### Non-fiction (100 examples, local attacker)

| Strategy | Accuracy |
|---|---:|
| no rewrite | 84% |
| simple | 81% |
| chain | 78% |
| chain-style-a | 76% |
| chain-style-b | 81% |
| chain-double | 74% |

### Balanced modern (100 examples, local attacker)

| Strategy | Accuracy |
|---|---:|
| no rewrite | 90% |
| simple | 93% |
| chain | 85% |
| chain-style-a | 86% |
| chain-style-b | 82% |
| chain-double | 75% |

Per-language accuracy for `chain-double`: en 90%, es 45%, ja 75%, pt 75%.

### Topic-disjoint modern (astra, 5 batches per strategy)

| Strategy | Accuracy |
|---|---:|
| no rewrite | 100% |
| simple | 100% |
| chain | 100% |
| chain-style-a | 100% |
| chain-style-b | 100% |

Only five of ten batches completed per strategy before OA issuance limits
interrupted the run. The full local-attacker run on this corpus gave
86% / 82% / 70% / 78% for original / simple / chain / chain-style-a.

### Aligned translations (100 examples, local attacker)

| Strategy | Accuracy |
|---|---:|
| no rewrite | 47% |
| simple | 20% |
| chain | 9% |
| chain-style-a | 18% |
| chain-style-b | 11% |
| chain-double | 6% |

Chance is 10%. This is the cleanest style-only test: every batch contains the
same verse ranges in ten translations, so content cannot identify the speaker.

### Astra on aligned translations (partial coverage)

- Original: 100% (10/10 batches).
- Simple: 90% (10/10 batches).
- Chain: 25% over 8 valid batches in one run; 28% over 5 batches in another.
- Chain-style-a: 36% over 5 batches.
- Chain-style-b: 30% over 1 valid batch.

These runs were limited by OA issuance budgets and ticket/recovery state, so
they are directional rather than a complete benchmark.

## What astra used to identify speakers

`scripts/explain_tells.py` asked astra to justify correct matches with quoted
evidence, then clustered the explanations. The top five recurring tells were:

1. **Justifying a technical choice by naming its condition, prerequisite, or
   cost.** Example: preferring a fix “since these characters are really only
   useful for TTY outputs.”
2. **Narrowing a claim to what the source or the writer's knowledge supports.**
   Example: “I've not seen confirmation one way or the other,” or
   distinguishing a linked article's title from its contents.
3. **Returning to recognizable technical subjects and specific vocabulary.**
   Examples: “stderr being TTY,” “Google Play Console,” “bloque PHP,”
   “elementos do DOM.”
4. **Explaining a subtle difference by holding shared behavior constant and
   isolating what changes.** Example: keeping “o mesmo resultado” and “o mesmo
   CIL” fixed while identifying a different execution cost.
5. **Using a short lead-in and a colon to introduce a source, example, or
   list.** Examples: “article I linked to: …”, “Problema:”, “Alternativa:”.

These are discourse and reasoning habits, not just topic or vocabulary. That
explains why translation chains hide style well when content is controlled,
but struggle on modern technical prose: the rewriter preserves how a person
structures an argument, qualifies claims, and introduces evidence.

## Caveats

- Local Qwen4 with thinking disabled is a weaker attacker than astra. Results
  from different attackers and corpora are not directly comparable.
- Modern corpora still contain content cues even with topic-disjoint splits:
  language, community, technical subject, code, URLs, and formatting survive
  rewriting by design.
- Astra coverage was limited by OA issuance budgets and ticket/recovery state.
  Treat astra numbers as directional and check `valid_batches` in the result
  files.
- The translation corpus is the cleanest style-only test, but it is also the
  least representative of everyday prose. Use it to measure style leakage,
  not to claim anonymity for arbitrary writing.
