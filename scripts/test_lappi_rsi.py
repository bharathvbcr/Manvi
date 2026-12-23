import json
import tempfile
import unittest
from pathlib import Path

import lappi_rsi as rsi


class FakeModel:
    def __init__(self):
        self.batches = []

    def generate(self, adapter, prompt, count):
        if count == 4:
            return ['wrong', 'fixed', 'wrong', 'fixed']
        return ['fixed' if adapter.name == 'round-1' and prompt.startswith('dev') else 'wrong']

    def train(self, adapter, batch, target):
        self.batches.append((adapter.name, batch))
        target.mkdir()


class TestLoop(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.out = Path(self.tmp.name) / 'out'
        self.data = {}
        for split in ('original', 'hard', 'mine', 'dev'):
            self.data[split] = [dict(task_id=split+str(i), prompt=split+str(i), answer='gold')
                                for i in range(10)]
        self.model = FakeModel()

    def run_loop(self, verify=lambda task, answer: answer == 'fixed'):
        return rsi.run(self.data, Path('incumbent'), self.out, self.model, verify)

    def test_failed_verification(self):
        with self.assertRaises(ValueError):
            self.run_loop(lambda *_: None)
        self.assertFalse((self.out / 'review.json').exists())

    def test_invalid_pairs(self):
        for a, b in [({}, {}), ({'a': False}, {'b': True}), ({'a': False}, {'a': 1})]:
            with self.assertRaises(ValueError):
                rsi.gate(a, b)

    def test_paired_gate(self):
        for n in (5, 6):
            self.assertEqual(rsi.gate(dict.fromkeys(range(n), False),
                                      dict.fromkeys(range(n), True))['eligible'], n == 6)
        self.assertFalse(rsi.gate(dict.fromkeys(range(601), False),
                                  {i: i < 6 for i in range(601)})['eligible'])

    def test_loop(self):
        self.run_loop()
        self.assertEqual([x for x, _ in self.model.batches], ['incumbent', 'round-1', 'round-1'])
        batch = self.model.batches[0][1]
        for prefix, count in [('original', 10), ('mine', 6), ('hard', 4), ('dev', 0)]:
            self.assertEqual(sum(r['task_id'].startswith(prefix) for r in batch), count)
        self.assertTrue(all(r['answer'] == 'fixed' for r in batch if r['task_id'].startswith('mine')))
        report = json.loads((self.out / 'review.json').read_text())
        self.assertEqual(Path(report['candidate']).name, 'round-1')

    def test_no_verified_data(self):
        self.run_loop(lambda *_: False)
        self.assertEqual(self.model.batches, [])

    def test_leakage(self):
        self.data['mine'][0]['prompt'] = ' dev0 '
        with self.assertRaises(ValueError):
            self.run_loop()
