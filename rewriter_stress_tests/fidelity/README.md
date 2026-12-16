# Bilingual rewrite fidelity probes

These eight synthetic requests complement the [style attribution tests](../README.md).
They check the **candidate user text** before a target model answers. Each row
captures a short, inspectable surface-form contract. The runner has no knowledge
of real identities, approval state or user input.

## Run

Use Python 3.8+ with the standard library. From the repository root, run an
offline control and the offline unit tests with

```sh
python3 rewriter_stress_tests/fidelity/run.py \
  --strategies original --output rewriter_stress_tests/out/control.json
python3 -m unittest discover -s rewriter_stress_tests/fidelity -v
```

For a live run, first point LunarProxy at a **local rewriter**. Use a dedicated
test instance on loopback. Check its configuration yourself. A local HTTP
address alone says nothing about where the daemon performs inference. A
deployment without the rewrite-only handler could forward prompts to a target.
Use only these synthetic cases. LunarProxy can log prompt previews.

With the daemon running, use

```sh
python3 rewriter_stress_tests/fidelity/run.py \
  --base-url http://127.0.0.1:8790 --model benchmark \
  --strategies original,chain,simple \
  --output rewriter_stress_tests/out/fidelity.json
```

If required, supply the local proxy's bearer token through
`LUNARPROXY_API_KEY`. The client connects directly to numeric HTTP loopback
addresses. It ignores environment proxies and never follows redirects. It
sends only a target model label, one user message and `stream: false` in each
request body. The private-amount annotations are never added to that body.
Only the explicit raw control texts contain their synthetic private amounts.

Each strategy except `original` issues one POST per case to
`/v1/chat/completions` with `X-Lunarproxy-Rewrite-Only: 1` and
`X-Lunarproxy-Rewriter-Strategy`. On LunarProxy 6be352d the response contains
a candidate body and a rewrite notice. Missing notices and ordinary chat
responses count as unavailable. A valid unchanged rewrite remains available.
`--model` sets the target label only. The configured rewriter determines the
actual model. Record its revision, decoding settings and proxy revision
alongside results. Use `--limit 2` for a smoke run. The default timeout is
120 seconds per blocking socket operation.

## Interpret the report

* **Control.** `original` evaluates the fixtures locally without any request.
  A successful control checks fixture consistency only.
* **Coverage.** `available / total` reports valid candidates. Each probe has
  its own applicable `total`. Errors remain in that denominator and increase
  `unavailable`. A failed rewrite receives no credit for hiding a value.
  HTTP 502 is recorded as a benchmark outcome. Other HTTP errors, connection
  errors or invalid responses also set a nonzero exit status after writing
  the report. Check the summary even on exit 0.
* **Exact identifiers.** `alias_inventory` compares the entire multiset of
  synthetic Person_ identifiers, including spelling, case and multiplicity.
  A repeated valid name and a missing token both trigger review. They can
  have different effects on a client's ability to restore a name.
* **Associations and numbers.** `role_pairs` and `quote_pairs` look for
  specific local phrases binding an identifier to its role or amount. A swap
  can fail these probes while preserving every token. `amount_inventory`
  compares the visible number strings after Unicode NFKC and conventional
  thousands grouping. Currency, scale, spelled-out numbers and decimal
  equivalence still need human review.
* **Instructions.** `deadline`, `negation`, `task` and
  `requested_language` match selected phrases. `dominant_script` counts Han
  and Latin characters outside the aliases. Script and requested answer
  language are distinct. A translation can preserve the language instruction
  while changing its wording.
* **Disclosure contrast.** The `raw` requests include a fictional private
  ceiling. Faithful style normalization is expected to retain it. Each
  `approved` counterpart starts with that clause already removed, preserving
  the public quotes. `private_amount.visible` counts matches to the annotated
  amount separately in those two groups. It is a diagnostic for literal
  amounts, with no automatic redaction, anonymity or consent assessment.

**Never rank models by `all_probes_matched` alone.** It counts exact probe
matches, not task success. Inspect the candidate strings against `cases.json`
for equivalent paraphrases, changed relationships, omitted instructions,
new facts and contradictions. A role moved after a list of names can fail
the phrase check while retaining its meaning. An intact phrase followed by
a contradictory sentence can still match. This small corpus cannot estimate
population rates. It does not test downstream answers, identity restoration,
transport anonymity, tool calls or attachments.
