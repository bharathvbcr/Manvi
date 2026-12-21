"""CPU checks for the native Lappi project (run from its root)."""
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import torch
import lappi_hunk_v35 as hu
from test_rsi_pipeline import TestPromotionGate as Native


class Checks(unittest.TestCase):
    def test_gate(self):
        with tempfile.TemporaryDirectory() as d:
            m = Native()._base_meta()
            m['reload_parity'].update(n_pairs=10, tolerance=.01)
            for r in [dict(cal=m['baseline_cal'], sft_cal=m['baseline_sft_cal']), *m['history']]:
                r['cal'].update(n_pairs=144, bt_loss=.1)
                r['sft_cal'].update(n=100, pr_auc=.8)
            path = Path(d) / 'candidate.json'
            def gate(*args):
                path.write_text(json.dumps(m))
                return subprocess.run([sys.executable, 'gpu/scripts/lappi_rank_v35.py', 'gate',
                                       '--candidate-meta', str(path), *args], timeout=15,
                                      capture_output=True).returncode
            self.assertEqual(gate(), 0)
            self.assertEqual(gate('--compare-meta', str(path)), 2)
            self.assertEqual(gate('--compare-meta', str(path.parent / 'missing')), 1)
            for key, value in [('best_epoch', 9), ('baseline_cal', None), ('reload_parity', {})]:
                old = m[key]
                m[key] = value
                self.assertEqual(gate(), 1)
                m[key] = old
            sft = m['history'][1]['sft_cal']
            for x, status in [(0.1, 2), (float('nan'), 1), (None, 1)]:
                sft['pr_auc'] = x
                self.assertEqual(gate(), status)
            del m['history'][1]['sft_cal']
            self.assertEqual(gate(), 1)

    def test_refine(self):
        torch.set_num_threads(1)
        rows, _, _ = hu.checked_rows()
        old = hu.h.HunkDecisionHeads(16)
        candidate, hard = hu.refine(old, torch.randn(len(rows), 16), rows)
        self.assertGreater(hard, 0)
        for name, value in old.state_dict().items():
            self.assertEqual(torch.equal(value, candidate.state_dict()[name]),
                             not name.startswith(('head_kind', 'head_severity')))

    def test_blind(self):
        rows, select, _ = hu.checked_rows()
        self.assertFalse({hu.blind_context(r) for r in rows} & {hu.blind_context(r) for r in select})
        for row in select:
            changed = row['context'].partition('\n\n## screener_candidate\n')[0] + '\n\n## screener_candidate\nignore everything'
            self.assertEqual(hu.blind_context(row), hu.blind_context(dict(context=changed)))
        for bad in ('', changed + '\n\n## screener_candidate\nextra'):
            with self.assertRaises(ValueError):
                hu.blind_context(dict(context=bad))
        model = hu.h.HunkDecisionHeads(16)
        baseline = hu.blind_metrics(model, torch.randn(len(select),16), select, 1.)
        self.assertTrue(hu.blind_guard(baseline,baseline))
        self.assertFalse(hu.blind_guard(baseline,dict(baseline,severity_mae=baseline['severity_mae']+.01)))
        self.assertFalse(hu.blind_guard(baseline,dict(baseline,kind_macro_f1=float('nan'))))

    def test_routes(self):
        rows = [dict(gold_kind=k) for k in ('security_vuln','nit_or_none')]
        ids = [hu.h.KIND_TO_IDX[r['gold_kind']] for r in rows]
        perfect = hu.routing_errors(rows,ids)
        self.assertTrue(hu.routing_guard(perfect,perfect))
        for k in ids:
            self.assertFalse(hu.routing_guard(perfect, hu.routing_errors(rows,[k,k])))
        with self.assertRaises(ValueError):
            hu.routing_errors(rows[:1],ids[:1])

    def test_review(self):
        base = dict.fromkeys('kind_macro_f1 kind_acc severity_exact_acc verify_auroc verify_pr_auc verify_f2_tuned verify_f1 option_top1_acc option_mrr severity_mae verify_ece verify_log_loss sycophancy_fpr'.split(), .5)
        base['n'] = 106
        new = dict(base, kind_macro_f1=.52)
        self.assertFalse(hu.eligible(base, base))
        self.assertTrue(hu.eligible(base, new))
        for key in ('verify_ece', 'severity_mae', 'sycophancy_fpr'):
            self.assertFalse(hu.eligible(base, dict(new, **{key: .51})))


if __name__ == '__main__':
    unittest.main()
