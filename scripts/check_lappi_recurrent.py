"""CPU contract tests. Run from the Lappi host project root."""
import unittest
import torch
from lappi_recurrent import Triage, objective, load_splits, encode


class Tests(unittest.TestCase):
    def setUp(self):
        torch.manual_seed(42)
        self.tied = Triage(torch.zeros(234),torch.ones(234),2)
        torch.manual_seed(42)
        self.control = Triage(torch.zeros(234),torch.ones(234),2,untied=True)

    def test_same_function_before_training(self):
        x = torch.randn(6,234)
        torch.testing.assert_close(self.tied(x),self.control(x),rtol=0,atol=0)
        self.tied(x).sum().backward()
        self.control(x).sum().backward()
        for p,a,b in zip(self.tied.block.parameters(),self.control.block.parameters(),
                         self.control.second.parameters(),strict=True):
            torch.testing.assert_close(p.grad,a.grad+b.grad)

    def test_preference_direction(self):
        z = torch.zeros(2,3,requires_grad=True)
        loss = objective(z,torch.arange(2),torch.tensor([[1.,0.],[0.,1.]]),torch.tensor([[0,1]]))
        loss.backward()
        self.assertEqual(z.grad.sign().tolist(),[[-1,1,1],[1,-1,-1]])

    def test_feature_segments(self):
        with self.assertRaises(ValueError):
            Triage(torch.zeros(233),torch.ones(233),2)
        with self.assertRaises(ValueError):
            Triage(torch.zeros(234),torch.ones(234),3)
        _,_,rows,pairs = load_splits()
        x,one,y,two,_ = encode(rows,pairs)
        self.assertEqual(x.shape[1],234)
        self.assertLess(len(x),len(one)+2*len(two))
        self.assertTrue(torch.isfinite(objective(self.tied(x),one,y,two)))


if __name__=='__main__':
    unittest.main()
