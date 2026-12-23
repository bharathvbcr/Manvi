"""Offline checks for the paired specialist ablation in experiments/q38."""
import unittest
import torch
from lappi_q38_pilot import target,tasks
import lappi_paired as p


class Checks(unittest.TestCase):
    def test_schedule(self):
        rows=tasks(True)
        schedule=p.schedule(rows)
        self.assertEqual(len(schedule),96)
        self.assertEqual(schedule,p.schedule(rows))
        for role in (0,1):
            selected=[pair[role] for pair in schedule]
            self.assertEqual(sum(target(r,role) for r in selected),48)
            self.assertEqual(len({r['task_id'] for r in selected}),96)
        for pos,neg in zip(schedule[::2],schedule[1::2]):
            self.assertEqual(pos[0]['group'],neg[0]['group'])
            self.assertNotEqual(target(pos[0],0),target(neg[0],0))
        with self.assertRaises(ValueError):
            p.schedule(rows[:3])

    def test_penalty(self):
        y=torch.tensor([1.,0.])
        agree=torch.tensor([1.,-1.,1.,-1.])
        disagree=torch.tensor([2.,-2.,0.,0.],requires_grad=True)
        loss=p.objective(disagree,y)
        self.assertLess(float(p.objective(agree,y)),loss.item())
        torch.testing.assert_close(loss,p.objective(disagree.roll(2),y),rtol=0,atol=1e-7)
        loss.backward()
        self.assertTrue(torch.isfinite(disagree.grad).all())

    def test_collapse(self):
        y=torch.tensor([1,0,1,0],dtype=torch.bool)
        stats=p.summarize(torch.ones(2,4),y)
        self.assertEqual(stats['balanced'],.5)
        self.assertEqual(stats['false_alerts'],2)
        self.assertEqual(stats['specificity'],0)
        with self.assertRaises(ValueError):
            p.summarize(torch.full((2,4),float('nan')),y)


if __name__=='__main__':
    unittest.main()
