"""Run beside lappi_blend on the training host with CUDA hidden."""
import unittest
from unittest.mock import patch
from pathlib import Path

if not Path('gpu/scripts/lappi_scoring.py').is_file():
    raise unittest.SkipTest('requires Lappi training host')

import torch
import peft
import lappi_blend as b


class Tests(unittest.TestCase):
    def test_effective(self):
        torch.manual_seed(4)
        model = peft.get_peft_model(torch.nn.Sequential(*(torch.nn.Linear(4, 4) for _ in range(252))),
                                    peft.LoraConfig(r=2, target_modules=[str(i) for i in range(252)], use_dora=True))
        with torch.no_grad():
            for name, param in model.named_parameters():
                if 'lora_B' in name:
                    param.normal_()
                if 'magnitude' in name:
                    param.mul_(1.2)
            endpoints = b.endpoints(model)
            w, old, new = next(iter(endpoints.values()))
            layer = model.base_model.model[0]
            x = torch.randn(3, 4)
            expected = layer(x)
            with model.disable_adapter():
                b.apply(endpoints, 'full')
                torch.testing.assert_close(layer(x), expected)
                b.apply(endpoints, 'half')
                torch.testing.assert_close(w, (old + new) / 2)
                b.apply(endpoints, 'base')
                torch.testing.assert_close(w, old)
        self.assertEqual(b.alpha('mlp_half', 'x.mlp.gate_proj'), .5)
        self.assertEqual(b.alpha('mlp_half', 'x.mlp.down_proj'), .75)
        self.assertEqual(b.alpha('mlp_half', 'x.self_attn.v_proj'), 1.)

    def test_reject(self):
        p = dict(n_pairs=144, pairwise_acc=.67, mean_logit_margin=.68, order_flip_rate=.05, bt_loss=.54)
        s = dict(n=351, log_loss=.64, order_flip_rate=.09, roc_auc=.68, pr_auc=.69)
        better = dict(p, pairwise_acc=.71)
        self.assertIsNotNone(b.rank((p, s), (better, s)))
        for q, t in [(p, s), (dict(better, order_flip_rate=.11), s), (better, dict(s, log_loss=.72))]:
            self.assertIsNone(b.rank((p, s), (q, t)))
        with self.assertRaises(ValueError):
            b.rank((p, s), (better, dict(s, log_loss=float('nan'))))

    def test_idle(self):
        from lappi_direction import GATES, TRIAL
        gates = {**GATES, TRIAL.name: 'REJECT'}
        with patch.object(b, 'sample', return_value={'gates': gates, 'ready': False}), patch.object(b.json, 'loads', return_value={'phase': 'manual_review'}):
            self.assertFalse(b.idle())
            gates[TRIAL.name] = 'PROMOTE'
            with self.assertRaises(SystemExit):
                b.idle()


if __name__ == '__main__':
    unittest.main()
