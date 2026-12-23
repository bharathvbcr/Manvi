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

    def test_ordinal_parity(self):
        y = torch.tensor([1,2,3,4,2,1])
        x = torch.randn(len(y),3,requires_grad=True)
        expected = torch.stack([hu.h.corn_conditional_loss(v,int(s),'cpu') for v,s in zip(x,y)])
        actual = hu.ordinal_loss(x,y)
        torch.testing.assert_close(actual,expected)
        torch.testing.assert_close(torch.autograd.grad(actual.sum(),x)[0],torch.autograd.grad(expected.sum(),x)[0])

    def test_cached_heads(self):
        from transformers import Qwen3Config, Qwen3ForCausalLM
        from unittest.mock import patch
        class Tok:
            pad_token_id = 0
            def __call__(self, text, **kw):
                return {'input_ids':[1+ord(c)%60 for c in text[-50:]]}
        tok = Tok()
        model = Qwen3ForCausalLM(Qwen3Config(vocab_size=64,hidden_size=16,intermediate_size=32,
            num_hidden_layers=2,num_attention_heads=2,num_key_value_heads=2,head_dim=8)).eval().requires_grad_(False)
        texts = ['a','ab','a','abcd','bcd','aa','bb','aaa','cc','dd','ee']
        serial = hu.frozen_features(model,tok,texts,128,'cpu',serial=True)
        torch.testing.assert_close(hu.frozen_features(model,tok,texts,128,'cpu'),serial)
        with patch.object(hu.h,'extract_last_hidden_batch',side_effect=torch.cuda.OutOfMemoryError()):
            torch.testing.assert_close(hu.frozen_features(model,tok,texts,128,'cpu'),serial)
        with self.assertRaises(ValueError):
            hu.frozen_features(model.train(),tok,texts,128,'cpu')
        _, select, _ = hu.checked_rows()
        rows = select[:8]+select[-8:]
        old, new = hu.h.HunkDecisionHeads(16),hu.h.HunkDecisionHeads(16)
        temps = dict(T_verify=1.,T_kind=1.,T_option=1.)
        def native(head):
            return hu.h.evaluate_split(model,head,tok,rows,128,'cpu',temps=temps.copy(),f2_thresh=.2,use_prefix_cache=False)[0]
        expected = native(old)
        extract = hu.h.extract_last_hidden
        base,trial,_,_ = hu.cached_evaluation(model.eval(),tok,rows,128,'cpu',old,new,temps,.2)
        self.assertIs(extract,hu.h.extract_last_hidden)
        self.assertEqual(base,expected)
        self.assertEqual(trial,native(new))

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
