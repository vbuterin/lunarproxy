# Offline corpus controls

Run from the repository root using Python 3.8+ and its standard library.
The audit reads only the five [bundled inputs](data/). It prints aggregate
JSON including a SHA-256 digest of each file. No endpoint or saved run is needed.

```sh
python3 rewriter_stress_tests/audit_corpora.py rewriter_stress_tests/data
python3 -m unittest discover -s rewriter_stress_tests -p test_audit_corpora.py
```

## What the scores mean

Each corpus has ten speaker labels, ten test passages per speaker and fifteen
stored references per speaker. As in [the attribution script](../scripts/attribute_style.py),
only the **first ten references** per speaker enter a profile. The controls
score all 100 original test passages independently, without a batch limit,
rewriting or a one-to-one matching constraint.

| Corpus at `6be352d` | Character trigrams | Words | Language-only chance |
|---|---:|---:|---:|
| modern_balanced | 80% | 72% | 40% |
| modern_topic | 80% | 69% | 50% |
| topic_disjoint_modern | 68% | 63.1% | 40% |
| translations | 28% | 27% | 10% |
| nonfiction | 44% | 32% | unavailable |

For each profile, pool lowercased character trigram counts or Unicode
`\w+` token counts across references without crossing passage boundaries.
Match each test passage by cosine similarity. Word segmentation is crude for
languages without spaces. Tied best matches split one point equally
(`math.isclose` with relative tolerance 1e-9 and absolute tolerance 1e-12).
An empty vector scores zero against every profile. The `all_zero` count
includes every query with no shared features. One such ten-way tie explains
the 0.1 point in the topic-disjoint word score.

Uniform guessing scores 10% in expectation. With the true language label,
guessing uniformly among speakers of that language scores one tenth per
distinct language because every speaker has equal test weight.
`within_language` uses the same label to restrict the cosine search.
Both language controls return null if any speaker lacks a language field.
These scores show how much signal original passages carry, including topic
and vocabulary. They cannot establish privacy after rewriting.

## Reading the split checks

- Exit 0 means the checked splits passed. Exit 1 includes the report but
  flags exact test/reference overlap anywhere inside one corpus, including
  unused references, or a shared story/question ID for the same speaker
  in the disjoint corpus. The topic count sums distinct overlapping IDs
  per speaker. Different threads can still discuss the same subject.
- Exit 2 signals missing or malformed input. The script checks label
  uniqueness, passage lists and counts, and positive integer topic IDs
  aligned with the disjoint corpus passages.
- Overlap counts use distinct exact strings. Fields containing `used`
  count only the active references. Speaker labels can be aliases.
  Cross-corpus reuse is informational. For example, `modern_balanced`
  and `modern_topic` share seven labels and four test passages. Six tests
  from the former occur in the latter's active references and five in
  the reverse direction. Treat the corpora as correlated samples.
