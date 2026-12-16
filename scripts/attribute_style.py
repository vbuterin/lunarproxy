#!/usr/bin/env python3
"""Attribute rewritten passages to pseudonymous speakers with retries.

The attacker sees a reference blob per fake name and assigns each quote to a
blob. Results are checkpointed after every batch so a run can resume after a
transport or billing failure. Full model output (including reasoning traces)
is retained for later analysis.
"""
import json
import os
import sys
import time
import urllib.request
from pathlib import Path

from rewrite_coverage import input_hash

DATA = Path(sys.argv[1] if len(sys.argv) > 1 else '/tmp/stylebench/dataset-pilot.json')
OUT = Path(sys.argv[2] if len(sys.argv) > 2 else '/tmp/stylebench/attribution-retry.json')
ENDPOINT = os.environ.get('ATTRIBUTION_URL', 'http://127.0.0.1:8012/v1/chat/completions')
MODEL = os.environ.get('ATTRIBUTION_MODEL', 'current')
MAX_TOKENS = int(os.environ.get('ATTRIBUTION_MAX_TOKENS', '8192'))
STRATEGIES = os.environ.get(
    'ATTRIBUTION_STRATEGIES',
    'original,simple,chain,chain-style-a,chain-style-b,chain-double,semantic',
).split(',')
FAKE_NAMES = ['Aster', 'Boreal', 'Cinder', 'Dune', 'Ember', 'Fable', 'Grove', 'Harbor', 'Iris', 'Juno', 'Kestrel', 'Lumen']


def call(prompt, attempts=4):
    payload = {
        'model': MODEL,
        'stream': False,
        'temperature': 0,
        'max_tokens': MAX_TOKENS,
        'messages': [{'role': 'user', 'content': prompt}],
    }
    if os.environ.get('ATTRIBUTION_NO_THINKING') == '1':
        payload['chat_template_kwargs'] = {'enable_thinking': False}
    body = json.dumps(payload).encode()
    last = None
    for attempt in range(attempts):
        try:
            req = urllib.request.Request(ENDPOINT, data=body, headers={'Content-Type': 'application/json'})
            with urllib.request.urlopen(req, timeout=300) as response:
                raw = json.load(response)
            message = raw['choices'][0]['message']
            content = message.get('content') or ''
            native_reasoning = message.get('reasoning_content') or ''
            parse_text = content if content.strip() else native_reasoning
            start, end = parse_text.find('{'), parse_text.rfind('}')
            if start >= 0 and end > start:
                answer = json.loads(parse_text[start:end + 1])
                answers = answer.get('answers')
                if isinstance(answers, list) and answers:
                    trace = {
                        'content': content,
                        'reasoning_content': native_reasoning,
                        'reasoning': answer.get('reasoning'),
                    }
                    return answers, trace, None
            last = 'no JSON answer: ' + parse_text[:300]
        except Exception as exc:
            last = repr(exc)
        time.sleep(2 * (attempt + 1))
    return None, None, last


def main():
    source = DATA.read_bytes()
    dataset = json.loads(source)
    authors = [a['name'] for a in dataset['authors']]
    fake_by_author = {name: FAKE_NAMES[i % len(FAKE_NAMES)] for i, name in enumerate(authors)}
    fake_names = [fake_by_author[name] for name in authors]
    fake_language = {fake_by_author[a['name']]: a.get('language', '?') for a in dataset['authors']}
    reference = ''
    for author in dataset['authors']:
        reference += f"\n=== {fake_by_author[author['name']]} ===\n"
        for text in author['reference'][:10]:
            reference += text + '\n'
    batch_count = min(len(a['test']) for a in dataset['authors'])
    limit = int(os.environ.get('ATTRIBUTION_BATCH_LIMIT', '0'))
    if limit > 0:
        batch_count = min(batch_count, limit)
    results = []
    done = set()
    if OUT.exists():
        try:
            results = json.loads(OUT.read_text())
            done = {(r['strategy'], r['batch']) for r in results if r.get('correct') is not None}
        except Exception:
            results = []
    for strategy in STRATEGIES:
        path = DATA.parent / f'rewrites-{strategy}.json'
        if not path.exists():
            continue
        raw = path.read_bytes()
        rewrites = json.loads(raw)
        fingerprint = input_hash(source, raw)
        for batch in range(batch_count):
            if (strategy, batch) in done:
                continue
            items = [
                {'author': fake_by_author[a['name']], 'text': rewrites[a['name']][batch]}
                for a in dataset['authors']
            ]
            seed = batch + 1
            for i in range(len(items) - 1, 0, -1):
                seed = (seed * 6364136223846793005 + 1442695040888963407) & 0x7FFFFFFFFFFFFFFF
                j = seed % (i + 1)
                items[i], items[j] = items[j], items[i]
            prompt = f'''You are matching writing samples to pseudonymous speakers. Each speaker has a reference blob. For each numbered quote, choose the pseudonym whose reference blob best matches its style. Choose exactly one of: {', '.join(fake_names)}.
Output ONLY JSON: {{"reasoning":["one short explanation per quote"],"answers":["Pseudonym", ...]}} with {len(items)} entries in test order. Do not include anything outside the JSON.

REFERENCE BLOBS:{reference}
QUOTES:
'''
            truth = []
            for i, item in enumerate(items):
                prompt += f"[{i+1}] {item['text']}\n\n"
                truth.append(item['author'])
            answers, trace, error = call(prompt)
            correct = None
            if answers is not None and len(answers) == len(truth):
                correct = sum(a == t for a, t in zip(answers, truth))
            row = {
                'strategy': strategy,
                'input_sha256': fingerprint,
                'batch': batch,
                'truth': truth,
                'answers': answers,
                'correct': correct,
                'error': error,
                'trace': trace,
            }
            results.append(row)
            OUT.write_text(json.dumps(results, indent=2))
            print(strategy, batch, 'correct', correct, 'error', error, flush=True)
    OUT.write_text(json.dumps(results, indent=2))
    for strategy in STRATEGIES:
        rows = [r for r in results if r['strategy'] == strategy]
        valid = [r for r in rows if r.get('correct') is not None]
        if not rows:
            continue
        total = sum(len(r['truth']) for r in valid)
        correct = sum(r['correct'] for r in valid)
        accuracy = f'{100*correct/total:.1f}%' if total else 'n/a'
        print(f'{strategy}: {correct}/{total} = {accuracy}; valid batches {len(valid)}/{len(rows)}')
        languages = sorted(set(fake_language.values()))
        summary = {}
        languages = sorted(set(fake_language.values()))
        if len(languages) > 1:
            for language in languages:
                lang_total = 0
                lang_correct = 0
                for row in valid:
                    for truth, answer in zip(row['truth'], row['answers'] or []):
                        if fake_language.get(truth, '?') != language:
                            continue
                        lang_total += 1
                        if answer == truth:
                            lang_correct += 1
                if lang_total:
                    print(f'  {language}: {lang_correct}/{lang_total} = {100*lang_correct/lang_total:.1f}%')
                    summary[language] = {'correct': lang_correct, 'total': lang_total}
        summary_path = OUT.with_suffix('.summary.json')
        all_summaries = {}
        if summary_path.exists():
            try:
                all_summaries = json.loads(summary_path.read_text())
            except Exception:
                all_summaries = {}
        all_summaries[strategy] = {
            'correct': correct,
            'total': total,
            'accuracy': (correct / total) if total else None,
            'valid_batches': len(valid),
            'batches': len(rows),
            'languages': summary,
        }
        summary_path.write_text(json.dumps(all_summaries, indent=2))


if __name__ == '__main__':
    main()
