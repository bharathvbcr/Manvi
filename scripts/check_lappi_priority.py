"""Offline checks from Lappi root, PYTHONPATH=gpu/scripts."""
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
import torch
import lappi_priority as queue
from lappi_screen import half_steps, worthwhile
from lappi_looped import SPEC
from check_lappi_looped import tiny


class Checks(unittest.TestCase):
    def test_solver(self):
        model=tiny().eval()
        x=torch.arange(7)[None,:]
        with torch.inference_mode():
            baseline=model(x,use_cache=False).logits
            hits=[]
            handle=model.model.layers[16].register_forward_hook(lambda *a: hits.append(1))
            hooks=half_steps(model,SPEC)
            out=model(x,use_cache=False).logits
            self.assertEqual(len(hits),2)
            self.assertFalse(torch.equal(out,baseline))
            torch.testing.assert_close(out,model(x,use_cache=False).logits)
            torch.testing.assert_close(out[:,:4],model(x[:,:4],use_cache=False).logits)
            for h in hooks+[handle]:
                h.remove()
            torch.testing.assert_close(model(x,use_cache=False).logits,baseline)

    def test_gate(self):
        p=dict(n_pairs=144,pairwise_acc=.67,mean_logit_margin=.68,bt_loss=.54,order_flip_rate=.05)
        s=dict(n=351,roc_auc=.68,pr_auc=.69,log_loss=.64,order_flip_rate=.09,pair_correct_pc=.39)
        win=dict(p,pairwise_acc=.71)
        self.assertTrue(worthwhile((p,s),(win,s)))
        for pair,single in [(p,s),(win,dict(s,log_loss=.72)),(win,dict(s,pair_correct_pc=.37)),(dict(win,bt_loss=.56),s)]:
            self.assertFalse(worthwhile((p,s),(pair,single)))

    def test_independent_stages(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)/'trial'
            names=[]
            def launch(cmd,**kwargs):
                name=cmd[-1]
                names.append(name)
                if name!='balanced':
                    queue.save(root/(name+'.json'),dict(status='SKIP_COST'))
                return queue.subprocess.CompletedProcess(cmd,int(name=='balanced'))
            with patch.object(queue,'RUN',root),patch.object(queue,'META',Path(tmp)),patch.object(queue,'preflight'),patch.object(queue,'idle',side_effect=[False]+[True]*20),patch.object(queue.subprocess,'run',side_effect=launch),patch.object(queue.time,'sleep'):
                queue.watch()
            self.assertEqual(names,['balanced','grounded','temperature','screen'])
            self.assertEqual(queue.read(root/'status.json')['jobs']['loop'],'SKIP_NO_EVIDENCE')

    def test_busy(self):
        with patch.object(queue,'idle',return_value=False):
            with self.assertRaises(RuntimeError):
                queue.stage('grounded')


if __name__=='__main__':
    unittest.main()
