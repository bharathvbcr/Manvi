"""Synthetic paired-order LoRA ablation. Same 96 optimizer steps and four sequences/step as pilot."""
from collections import defaultdict
import json
import random
import sys
import time
import torch
from torch.nn import functional as F
from lappi_q38_pilot import (OUT,build,validate,target,tasks,compute,load,specialists,loop,
                              save,save_file,load_file,ROOT)

DEST=OUT/'paired'


def schedule(rows):
    rng=random.Random(72)
    by_group=defaultdict(dict)
    for r in rows:
        by_group[r['group']][json.loads(r['answer'])['effect']]=r
    if len(by_group)<48 or any(set(g)!={'preserved','masked','propagated'} for g in by_group.values()):
        raise ValueError('incomplete matched groups')
    engineering=[]
    for i,g in enumerate(rng.sample(list(by_group.values()),48)):
        engineering.extend([g['propagated'],g['masked' if i%2 else 'preserved']])
    policy=[]
    for flag in (True,False):
        policy.extend(rng.sample([r for r in rows if target(r,1)==flag],48))
    rng.shuffle(policy)
    return list(zip(engineering,policy,strict=True))


def objective(logits,y):
    # Aligned logit signs always mean Yes. Penalize probability disagreement, not raw confidence.
    z=logits.reshape(2,-1)
    loss=F.binary_cross_entropy_with_logits(z,y.expand_as(z))
    a,b=z.sigmoid()
    return loss+.25*(a-b).square().mean()


def summarize(z,y):
    if z.shape!=(2,len(y)) or not torch.isfinite(z).all() or not y.any() or y.all():
        raise ValueError('invalid diagnostic')
    pred=z.mean(0)>0
    recall=pred[y].float().mean().item()
    spec=(~pred[~y]).float().mean().item()
    return dict(n=len(y),positives=int(y.sum()),recall=recall,specificity=spec,balanced=(recall+spec)/2,
                false_alerts=int((pred&~y).sum()),misses=int((~pred&y).sum()),
                flip=float(((z[0]>0)!=(z[1]>0)).float().mean()),
                loss=F.binary_cross_entropy_with_logits(z.mean(0),y.float()).item())


@torch.no_grad()
def evaluate(model,tok,rows,mods,assist):
    model.eval()
    results={}
    for role in (0,1):
        scores=[]
        start=time.monotonic()
        for i in range(0,len(rows),4):
            part=rows[i:i+4]
            z=compute(model,tok,part*2,[role]*8,[False]*4+[True]*4,mods,assist)
            scores.append(z.reshape(2,4))
        z=torch.cat(scores,dim=1).cpu()
        y=torch.tensor([target(r,role) for r in rows])
        results[['engineering','policy'][role]]=dict(**summarize(z,y),seconds=time.monotonic()-start)
    return results


def restore(model,path):
    expected={n:p for n,p in model.named_parameters() if p.requires_grad}
    saved=load_file(path)
    if saved.keys()!=expected.keys():
        raise ValueError('adapter key mismatch')
    with torch.no_grad():
        for name,t in saved.items():
            if t.shape!=expected[name].shape or t.dtype!=expected[name].dtype or not torch.isfinite(t).all():
                raise ValueError(name)
            expected[name].copy_(t)


def pilot():
    from lappi_q38_queue import idle
    if not idle():
        raise RuntimeError('GPU busy')
    torch.manual_seed(72)
    # New instance indices; same synthetic families, not an independent real-world test.
    rows=[r for r in build('challenge',60) if int(r['group'].split(':')[-1])>=44]
    validate(rows)
    if len(rows)!=96 or set(r['prompt'] for r in rows)&set(r['prompt'] for r in tasks()):
        raise ValueError('invalid evaluation slice')
    DEST.mkdir()
    model,tok=load('mixed')
    model.cuda()
    mods=specialists(model)
    params={name:p for name,p in model.named_parameters() if p.requires_grad}
    initial={name:p.detach().cpu().clone() for name,p in params.items()}
    def measure(name):
        stats=evaluate(model,tok,rows,mods,False)
        print(name,stats,flush=True)
        save(DEST/(name+'.json'),stats)
        return stats
    base=measure('base')
    restore(model,OUT/'dual.safetensors')
    control=measure('original')
    with torch.no_grad():
        for name,p in params.items():
            p.copy_(initial[name])
    opt=torch.optim.AdamW(list(params.values()),lr=1e-4,weight_decay=0.)
    model.train()
    for step,pair in enumerate(schedule(tasks(True))):
        y=torch.tensor([target(r,i) for i,r in enumerate(pair)],device='cuda',dtype=torch.float32)
        opt.zero_grad(set_to_none=True)
        z=compute(model,tok,pair*2,[0,1,0,1],[False,False,True,True],mods)
        loss=objective(z,y)
        loss.backward()
        torch.nn.utils.clip_grad_norm_(list(params.values()),1.,error_if_nonfinite=True)
        opt.step()
        if step%16==0:
            print(step,loss.item(),flush=True)
    path=DEST/'paired.safetensors'
    save_file({name:p.detach().cpu() for name,p in params.items()},path)
    restore(model,path)
    trial=measure('paired')
    assisted=evaluate(model,tok,rows,mods,True)
    save(DEST/'assisted.json',assisted)
    with loop(model,start=28,method='half'):
        combined=evaluate(model,tok,rows,mods,True)
    save(DEST/'report.json',dict(status='SYNTHETIC_ONLY',base=base,original=control,paired=trial,
                                assisted=assisted,assisted_loop=combined,peak_gib=torch.cuda.max_memory_allocated()/2**30))


if __name__=='__main__':
    pilot()
