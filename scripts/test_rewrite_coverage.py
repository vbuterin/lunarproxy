import json
import tempfile
import unittest
from pathlib import Path

from rewrite_coverage import input_hash, report


class CoverageTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.dataset = root / 'dataset.json'
        self.attribution = root / 'attribution.json'
        self.records = root / 'rewrites.json'
        self.strategies = ['original', 'simple', 'chain']
        authors = [dict(name=n, test=[n + str(i) for i in range(3)]) for n in 'AB']
        self.dataset.write_text(json.dumps(dict(authors=authors)))
        self.rows, self.scores = [], []
        for strategy in self.strategies:
            texts = {}
            for author in authors:
                name = author['name']
                texts[name] = []
                for i, source in enumerate(author['test']):
                    failed = (strategy, name, i) in [('simple', 'A', 1), ('chain', 'B', 2)]
                    changed = strategy != 'original' and not failed and i != 0
                    rewritten = source + '!' if changed else source
                    row = dict(strategy=strategy, author=name, index=i,
                               original=source, rewritten=rewritten)
                    if failed:
                        row['error'] = 'unavailable'
                    self.rows.append(row)
                    texts[name].append(rewritten)
            raw = json.dumps(texts).encode()
            (root / f'rewrites-{strategy}.json').write_bytes(raw)
            fingerprint = input_hash(self.dataset.read_bytes(), raw)
            for i in range(3):
                self.scores.append(dict(strategy=strategy, batch=i, truth=['A', 'B'],
                                        answers=['A', 'A'], correct=1, input_sha256=fingerprint))

    def evaluate(self, limit=0):
        self.records.write_text(json.dumps(self.rows))
        self.attribution.write_text(json.dumps(self.scores))
        return report(self.dataset, self.strategies, self.attribution, limit)['strategies']

    def test_no_op_and_failure_are_distinct(self):
        summaries = self.evaluate()
        simple = summaries['simple']
        self.assertEqual((simple['changed'], simple['unchanged'], simple['fallback']), (3, 2, 1))
        self.assertEqual(simple['rewrite_coverage'], 5 / 6)
        self.assertEqual(simple['fallback_batch_fraction'], 1 / 3)
        self.assertIsNone(summaries['original']['rewrite_coverage'])
        self.assertEqual(summaries['original']['control'], 6)
        self.assertEqual(simple['clean']['batch_ids'], [0, 2])
        self.assertEqual(summaries['chain']['clean']['batch_ids'], [0, 1])
        for s in summaries.values():
            self.assertEqual(s['paired'], dict(batch_ids=[0], correct=1, total=2, accuracy=0.5))

    def test_bad_and_retried_attribution(self):
        self.scores[0].update(error='HTTP 503', correct=0, answers=None)  # Go
        self.scores[1].update(correct=None, answers=['A'])  # Python
        self.scores.append(dict(self.scores[2]))
        summaries = self.evaluate()
        self.assertEqual(summaries['original']['clean']['total'], 2)
        self.assertIsNone(summaries['chain']['paired']['accuracy'])
        self.assertEqual(summaries['chain']['paired']['total'], 0)

    def test_old_and_mismatched_checkpoints(self):
        self.scores[0].pop('input_sha256')
        self.scores[1]['input_sha256'] = 'stale'
        self.assertEqual(self.evaluate()['original']['clean']['batch_ids'], [2])
        self.records.unlink()
        summary = report(self.dataset, self.strategies, self.attribution)['strategies']['simple']
        self.assertEqual(summary['unknown'], 6)
        self.assertIsNone(summary['rewrite_coverage'])
        self.assertIsNone(summary['clean']['accuracy'])

    def test_duplicates_missing_and_disagreements(self):
        self.rows.append(self.rows[0])
        self.rows[1]['rewritten'] = 'stale'
        del self.rows[2]
        self.assertEqual(self.evaluate()['original']['unknown_batches'], [0, 1, 2])

    def test_partial_run(self):
        simple = self.evaluate(limit=1)['simple']
        self.assertEqual(simple['fallback_batches'], [])
        self.assertEqual(simple['fallback'], 1)
        self.assertEqual(simple['clean']['batch_ids'], [0])
        self.assertNotIn('clean', report(self.dataset, self.strategies)['strategies']['simple'])
