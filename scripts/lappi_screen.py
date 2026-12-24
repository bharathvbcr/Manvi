"""Frozen, full-sequence recurrence screen. No test inputs or weight updates."""
import time
from functools import lru_cache
from lappi_rsi import save


def worthwhile(base, candidate):
    from lappi_blend import rank
    return (rank(base,candidate) is not None and candidate[1]['pair_correct_pc']>=base[1]['pair_correct_pc']
            and candidate[0]['bt_loss']<=base[0]['bt_loss'])


def half_steps(model, spec):
    import torch
    start,stop=spec['start'],spec['stop']
    layers=model.model.layers
    block=tuple(layers[start:stop])
    if len(layers)!=spec['layers'] or any(l.attention_type!='full_attention' for l in block):
        raise ValueError('unsupported layer layout')
    saved=[]
    def capture(module,args,kwargs):
        if kwargs.get('past_key_values') is not None or kwargs.get('use_cache'):
            raise ValueError('no KV cache for recurrence')
        if not saved:
            saved.append(args[0])
    def finish(module,args,kwargs):
        first=torch.lerp(saved[0],args[0],.5)
        x=first
        for layer in block:
            x=layer(x,**kwargs)
        saved.clear()
        return (torch.lerp(first,x,.5),),kwargs
    return [layers[start].register_forward_pre_hook(capture,with_kwargs=True),
            layers[stop].register_forward_pre_hook(finish,with_kwargs=True)]


def screen(out):
    from lappi_blend import MODEL,calibration,measure
    from lappi_ground_queue import PARENT,verify
    from lappi_looped import SPEC,install
    from lappi_scoring import dual_order_clean_margin
    from peft import PeftModel
    from transformers import AutoTokenizer,AutoModelForCausalLM
    import torch
    verify()
    pairs,rows=calibration()
    tok=AutoTokenizer.from_pretrained(MODEL,local_files_only=True)
    a,b=[tok.encode(x,add_special_tokens=False) for x in (' A',' B')]
    if len(a)!=1 or len(b)!=1 or a==b:
        raise ValueError('unexpected tokens')
    ids=torch.tensor(a+b,device='cuda')
    base=AutoModelForCausalLM.from_pretrained(MODEL,torch_dtype=torch.bfloat16,local_files_only=True,
                                             device_map={'':0},attn_implementation='sdpa')
    model=PeftModel.from_pretrained(base,str(PARENT),local_files_only=True).merge_and_unload().eval()
    results={}
    with torch.inference_mode():
        for name in ('plain','half_steps','tied'):
            handles=[]
            if name=='tied':
                install(model)
            elif name=='half_steps':
                handles=half_steps(model,SPEC)
            start=time.monotonic()
            @lru_cache(maxsize=None)
            def score(text):
                z,_,flip=dual_order_clean_margin(model,tok,text,ids,8192,'cuda')
                if not torch.isfinite(z):
                    raise ValueError('nonfinite margin')
                return z.item(),flip
            try:
                measurements=measure(score,pairs,rows)
            finally:
                for hook in handles:
                    hook.remove()
            results[name]=dict(metrics=measurements,seconds=time.monotonic()-start,unique=score.cache_info().currsize)
            save(out/f'screen_{name}.json',results[name])
            print(name,results[name],flush=True)
            if name=='plain' and (abs(measurements[0]['pairwise_acc']-.6701)>.01 or abs(measurements[1]['log_loss']-.645833)>.01):
                raise ValueError('unexpected SFT reference')
    return 'RUN_LOOP' if worthwhile(results['plain']['metrics'],results['tied']['metrics']) else 'SKIP_COST'
