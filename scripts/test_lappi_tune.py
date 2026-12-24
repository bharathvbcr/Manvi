import copy
import sys
import unittest
from pathlib import Path
from unittest.mock import patch, Mock

import lappi_tune as tune
import lappi_rsi_watch


class TuneTests(unittest.TestCase):
    def setUp(self):
        modules = patch.dict(sys.modules, rsi_watch_v34=lappi_rsi_watch, rsi_mine_and_gate=Mock())
        modules.start()
        self.addCleanup(modules.stop)
        import lappi_consistency as c
        self.train = c.TRAIN
        self.cmd = tune.candidate_command(self.train, Path('new'))
        p = dict(n_pairs=144,pairwise_acc=.6701,mean_logit_margin=.6829,bt_loss=.5421,order_flip_rate=.0556)
        s = dict(n=351,roc_auc=.684547,pr_auc=.695379,log_loss=.645833,order_flip_rate=.096866,pair_correct_pc=.3902)
        self.base = dict(baseline_cal=p,baseline_sft_cal=s,best_epoch=1,history=[dict(epoch=1,cal=p,sft_cal=s)],
                         reload_parity=dict(checked=True,passed=True,max_abs_diff=0,tolerance=.001,n_pairs=10),
                         lr=7e-6,beta=1,lambda_order=1,epochs=1,sft_replay_ratio=.5,sft_weight=1,bt_weight=.1,
                         merged_init_adapter=self.train[self.train.index('--init-adapter')+1],adapter_chain=['sft'],
                         max_seq_len=8192,cal_weight=.5,trainer_revision='v3.6',train_pairs=1702,
                         unique_train_pairs=1135,optimizer_updates=320)
        self.trial = copy.deepcopy(self.base)
        self.trial.update(lr=5e-6,history=[dict(epoch=1,cal=dict(p,pairwise_acc=.70),sft_cal=s.copy())])

    def check(self, gate='PROMOTE'):
        return tune.compare(self.base,self.trial,self.train,self.cmd,gate)['status']

    def test_isolated_lr(self):
        self.assertEqual([(a,b) for a,b in zip(self.train,self.cmd) if a!=b],
                         [('7e-6','5e-6'),(self.train[-1],'new')])
        self.assertEqual(self.check(),'MANUAL_REVIEW')
        self.assertEqual(self.check('REJECT'),'REJECT')

    def test_reject(self):
        row = self.trial['history'][0]
        for key,field,value in [('cal','order_flip_rate',.1111),('sft_cal','log_loss',.719502),
                                ('cal','pairwise_acc',.6701),('sft_cal','pair_correct_pc',.2)]:
            with patch.dict(row[key],{field:value}):
                self.assertEqual(self.check(),'REJECT')

    def test_invalid_comparison(self):
        for field,value in [('lr',7e-6),('optimizer_updates',1),('beta',float('nan'))]:
            with patch.dict(self.trial,{field:value}),self.assertRaises(ValueError):
                self.check()
        self.trial['reload_parity']['passed'] = False
        with self.assertRaises(ValueError):
            self.check()

    def test_busy_never_launches(self):
        import lappi_blend
        with patch.object(lappi_blend,'idle',return_value=False),patch.object(sys,'argv',['tune','--run']), \
                patch.object(sys,'path',sys.path.copy()),patch.object(tune.subprocess,'run') as run:
            with self.assertRaises(SystemExit):
                tune.main()
            run.assert_not_called()


if __name__=='__main__':
    unittest.main()
