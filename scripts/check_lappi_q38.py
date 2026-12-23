"""Offline Qwen3.8 hybrid and mixed-adapter contract tests. CUDA_VISIBLE_DEVICES='' required."""
import unittest
import torch
from transformers import Qwen3_5ForCausalLM, Qwen3_5TextConfig
import lappi_q38 as q


def tiny():
    torch.manual_seed(93)
    cfg=Qwen3_5TextConfig(vocab_size=80,hidden_size=32,intermediate_size=64,num_hidden_layers=8,
         num_attention_heads=2,num_key_value_heads=1,head_dim=16,linear_key_head_dim=8,linear_value_head_dim=8,
         linear_num_key_heads=2,linear_num_value_heads=2,rope_parameters={'rope_type':'default','rope_theta':10000.,
         'partial_rotary_factor':1.,'mrope_section':[2,3,3],'mrope_interleaved':True},use_cache=False)
    return Qwen3_5ForCausalLM(cfg).eval()


class Tests(unittest.TestCase):
    @torch.no_grad()
    def test_depth(self):
        m=tiny()
        ids=torch.arange(8)[None,:]
        base=m(ids,use_cache=False).logits
        seen=[]
        for i,layer in enumerate(m.model.layers):
            layer.register_forward_hook(lambda *args,i=i:seen.append(i))
        for method in ['half','residual']:
            seen.clear()
            with q.loop(m,0,method):
                z=m(ids,use_cache=False).logits
                self.assertEqual(seen,list(range(4))+list(range(8)))
                self.assertFalse(torch.equal(z,base))
                torch.testing.assert_close(z[:,:5],m(ids[:,:5],use_cache=False).logits,atol=1e-5,rtol=1e-4)
                with self.assertRaises(ValueError):
                    m(ids,use_cache=True)
            torch.testing.assert_close(m(ids,use_cache=False).logits,base,atol=0,rtol=0)
        with self.assertRaises(ValueError),q.loop(m,1):
            pass

    def test_training(self):
        m=tiny()
        ids=torch.arange(16).reshape(2,8)
        before=m(ids,use_cache=False).logits
        modules=q.specialists(m)
        params=[p for p in m.parameters() if p.requires_grad]
        self.assertEqual(len(params),2*len(modules))
        q.route(modules,torch.tensor([0,1]))
        torch.testing.assert_close(m(ids,use_cache=False).logits,before)
        with torch.no_grad():
            for layer in modules:
                layer.b.normal_(std=.01)
        def gradients(rows,which):
            q.route(modules,torch.tensor(which))
            m.zero_grad(set_to_none=True)
            z=m(rows,use_cache=False).logits
            z.square().mean((1,2)).sum().backward()
            return [p.grad.clone() for p in params]
        mixed=gradients(ids,[0,1])
        for i in range(2):
            solo=gradients(ids[i:i+1],[i])
            self.assertTrue(any(g[i].abs().max()>0 for g in solo))
            for a,b in zip(mixed,solo,strict=True):
                self.assertFalse(b[1-i].any())
                torch.testing.assert_close(a[i],b[i],rtol=1e-3,atol=1e-6)
        with self.assertRaises(ValueError):
            q.route(modules,torch.tensor([-1]))


if __name__=='__main__':
    unittest.main()
