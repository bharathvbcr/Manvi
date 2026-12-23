"""CPU regression checks, run in lappi-pr-data with PYTHONPATH=gpu/scripts."""
from pathlib import Path
import math
import unittest

import train_dpo_hard_errors as trainer


class TrainerTests(unittest.TestCase):
    def test_replay_order_and_cache(self):
        rows = trainer.load_jsonl(Path('datasets/v3/cloud_safe/pairwise_ranking/train.jsonl'))
        calls = []
        def score(text):
            calls.append(text)
            return float(len(text))
        replay = rows + rows[:11]
        values = trainer.reference_scores(replay, score)
        expected = [(len(r['better_context']), len(r['worse_context'])) for r in replay]
        self.assertEqual(values, expected)
        self.assertEqual(len(calls), len(set(calls)))
        print('reference contexts:', len(calls), 'uncached pair sides:', 2 * len(rows))
        with self.assertRaises(ValueError):
            trainer.reference_scores(rows[:1], lambda _: float('nan'))

    def test_epoch_windows(self):
        for n in [1, 7, 8, 9, 1135, 1702, 2297, 2580]:
            for size in [1, 3, 8]:
                for start in range(0, n, size):
                    steps = range(start+1, min(start+size,n)+1)
                    mass = sum(1/trainer.window_size(step, n, size) for step in steps)
                    self.assertAlmostEqual(mass, 1.)
                self.assertEqual(trainer.update_count(n, 3, size), 3*math.ceil(n/size))

    def test_rank_matches_gate(self):
        base = dict(roc_auc=.8, pr_auc=.7, log_loss=.4, order_flip_rate=.05)
        pair = dict(pairwise_acc=.8, order_flip_rate=.04, mean_logit_margin=.2)
        def passes(p, s):
            return trainer.checkpoint_rank_key(p, s, base, .005, .015, .01, base_pair=pair)[0]
        self.assertTrue(passes(pair, base))
        self.assertFalse(passes(pair, dict(base, pr_auc=.68)))
        self.assertFalse(passes(dict(pair, order_flip_rate=.08), base))
        self.assertFalse(passes(dict(pair, pairwise_acc=.7), base))


if __name__ == '__main__':
    unittest.main()
