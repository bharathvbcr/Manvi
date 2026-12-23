"""Training-host CPU equivalence and performance checks for Lappi DoRA."""
import copy
import tempfile
import time
from pathlib import Path

import torch
from torch.utils.checkpoint import checkpoint
from peft import get_peft_model, LoraConfig
from lappi_dora_cache import install


def model(dim):
    layer = torch.nn.Linear(dim, dim, bias=False).bfloat16()
    net = get_peft_model(torch.nn.Sequential(layer), LoraConfig(target_modules=['0'], use_dora=True, r=8, lora_alpha=16))
    with torch.no_grad():
        net.base_model.model[0].lora_B.default.weight.normal_(std=.01)
    return net


def equal(a, b):
    torch.testing.assert_close(a,b,rtol=0,atol=0)


def test():
    torch.manual_seed(4)
    ref = model(96)
    fast = copy.deepcopy(ref)
    opts = [torch.optim.AdamW(m.parameters(), lr=1e-4, fused=True) for m in (ref,fast)]
    assert install(fast,opts[1]) == 1
    mag = fast.base_model.model[0].lora_magnitude_vector.default
    for _ in range(3):
        for i in range(4):
            x = torch.randn(2,17,96,dtype=torch.bfloat16)
            outputs = []
            prev = mag._step_norm
            for m in (ref,fast):
                inp = x.clone().requires_grad_()
                y = checkpoint(m,inp,use_reentrant=False)
                y.float().square().mean().backward()
                outputs.append((y,inp.grad))
            if i:
                assert prev is mag._step_norm
            for u,v in zip(*outputs):
                equal(u,v)
            for a,b in zip(ref.parameters(),fast.parameters()):
                equal(a.grad,b.grad)
        for opt in opts:
            opt.step()
            opt.zero_grad(set_to_none=True)
        assert mag._step_norm is None
        for a,b in zip(ref.parameters(),fast.parameters()):
            equal(a,b)
        with torch.inference_mode():
            equal(ref(x),fast(x))
    with tempfile.TemporaryDirectory() as tmp:
        fast.save_pretrained(tmp)
        assert (Path(tmp)/'adapter_model.safetensors').is_file()
    print('PASS: checkpointed gradients, fused updates, inference, save, invalidation')


def bench():
    net = model(2048)
    x = torch.randn(1,128,2048,dtype=torch.bfloat16)
    for cache in (False,True):
        opt = torch.optim.AdamW(net.parameters())
        if cache:
            assert install(net,opt)==1
        for i in range(17):
            if i==1:
                start=time.monotonic()
            net(x).float().mean().backward()
        print('CPU 16 forwards + backwards, cache',cache,'seconds',round(time.monotonic()-start,3))


if __name__=='__main__':
    test()
    bench()
