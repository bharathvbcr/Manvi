"""Offline CPU architecture checks; run beside the native Lappi training scripts."""
import copy
import tempfile
import unittest
from pathlib import Path

import torch
from peft import LoraConfig, get_peft_model
from transformers import Qwen3Config, Qwen3ForCausalLM
import lappi_looped as loop
from lappi_scoring import save_adapter_chain


def tiny():
    torch.manual_seed(42)
    return Qwen3ForCausalLM(Qwen3Config(vocab_size=64,hidden_size=16,intermediate_size=32,
        num_hidden_layers=36,num_attention_heads=2,num_key_value_heads=2,head_dim=8,attention_dropout=0.))


class Checks(unittest.TestCase):
    def test_tied(self):
        m = tiny().eval()
        ids = torch.arange(6)[None,:]
        initial = m(ids,use_cache=False).logits
        params = list(map(id,m.parameters()))
        visits = []
        for i,l in enumerate(m.model.layers):
            l.register_forward_hook(lambda *args, i=i: visits.append(i))
        loop.install(m)
        result = m(ids,use_cache=False).logits
        self.assertEqual(visits,list(range(20))+list(range(16,36)))
        self.assertEqual(params,list(map(id,m.parameters())))
        self.assertFalse(torch.equal(initial,result))
        torch.testing.assert_close(result[:,:4],m(ids[:,:4],use_cache=False).logits)
        with self.assertRaises(ValueError):
            m(ids,use_cache=True)
        with self.assertRaises(ValueError):
            loop.install(m)

    def test_train_and_reload(self):
        base = tiny()
        fresh = copy.deepcopy(base)
        m = get_peft_model(base,LoraConfig(r=2,lora_alpha=4,target_modules=['q_proj'],use_dora=True,task_type='CAUSAL_LM'))
        m.enable_input_require_grads()
        loop.install(m)
        ids = torch.arange(6)[None,:]
        def grads():
            m.zero_grad()
            m.train()
            m(ids,use_cache=False).logits.float().square().mean().backward()
            return {n:p.grad.clone() for n,p in m.named_parameters() if p.requires_grad}
        reference = grads()
        m.gradient_checkpointing_enable(gradient_checkpointing_kwargs={'use_reentrant':False})
        actual = grads()
        self.assertTrue(any('layers.16.' in k and v.abs().max()>0 for k,v in actual.items()))
        for key in actual:
            torch.testing.assert_close(actual[key],reference[key])
        torch.optim.AdamW(m.parameters(),lr=.001).step()
        with tempfile.TemporaryDirectory() as path, torch.no_grad():
            folder = Path(path)
            m.save_pretrained(folder)
            save_adapter_chain(folder,[])
            loop.save_spec(m,folder)
            new,chain = loop.load_looped(fresh,folder)
            self.assertEqual(chain,[])
            torch.testing.assert_close(new.eval()(ids,use_cache=False).logits,m.eval()(ids,use_cache=False).logits,rtol=0,atol=0)
            (folder/loop.MANIFEST).write_text('{}')
            with self.assertRaises(ValueError):
                loop.load_looped(fresh,folder)


if __name__=='__main__':
    unittest.main()
