"""CPU-only regression checks on H100 host."""
import tempfile
import unittest
from unittest.mock import patch
from pathlib import Path
import time
import torch
import lappi_tenh_queue as q
import lappi_tenh_rank as rank
import lappi_tenh_bank as b
from lappi_tenh_utility import schedule, unique


class Checks(unittest.TestCase):
    def test_data(self):
        docs,rows,sha=b.data()
        tr=rank.subset(rows,'train')
        self.assertEqual(len(docs),3517)
        self.assertEqual(len(tr),3864)
        self.assertEqual(len(set(r['repo'] for r in tr)),7)
        order=schedule(tr,71)
        self.assertEqual(len(order),len(tr))
        self.assertEqual(len({r['task'] for r in order[:182]}),182)
        ids,rev=unique(tr[:12])
        self.assertEqual(torch.tensor(ids)[rev].tolist(),[r['idx'] for r in tr[:12]])
        self.assertAlmostEqual(rank.weights(tr,True).mean().item(),1,places=5)
        with self.assertRaises(ValueError):
            rank.scores(tr,torch.full((len(tr),),float('nan')))
        with tempfile.TemporaryDirectory() as d,patch.object(b,'DIR',Path(d)):
            (Path(d)/'manifest.json').write_text('{"sha":"bad"}')
            (Path(d)/'data.json').write_text('{}')
            with self.assertRaises(ValueError):
                b.data()

    def test_probe(self):
        docs,rows,sha=b.data()
        x=torch.randn(len(docs),32)
        _,epoch,w,report=rank.fit(x,rows,72,True)
        self.assertGreater(epoch,0)
        self.assertEqual(report['tasks'],40)
        self.assertTrue(torch.isfinite(w).all())
        self.assertEqual(rank.scores(rows,torch.zeros(len(rows)))['acc'],.5)

    def test_deadline(self):
        with tempfile.TemporaryDirectory() as d,patch.object(q,'DIR',Path(d)),patch.object(q,'ROOT',Path(d)),patch.object(q,'STATE',Path('.')),patch.object(q.subprocess,'Popen') as start:
            import json
            q.supervise([('first',1,[],[]),('second',1,[],['first'])],time.time()-1)
            jobs=json.loads((Path(d)/'queue.json').read_text())['jobs']
            start.assert_not_called()
            self.assertEqual(jobs['first'],'skipped: deadline')
            self.assertIn('blocked',jobs['second'])


if __name__=='__main__':
    unittest.main()
