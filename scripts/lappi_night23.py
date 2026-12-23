"""Offline 27B engineering-only matched counterfactual trial; no promotion or changes to guard."""
from collections import defaultdict
import fcntl
import hashlib
import json
import random
import time
from pathlib import Path

import torch
from torch.nn import functional as F
from lappi_q38_pilot import build,validate,load,specialists,target,compute,save,save_file,loop
from lappi_paired import restore,summarize,DEST
from lappi_q38_queue import ROOT,STATE,idle

OUT=Path('night23')
PARENT=DEST/'paired.safetensors'


def groups(split,lo,hi):
    rows=[r for r in build(split,hi) if int(r['group'].split(':')[-1])>=lo]
    validate(rows)
    by_id=defaultdict(dict)
    for row in rows:
        by_id[row['group']][json.loads(row['answer'])['effect']]=row
    triples=[]
    for items in by_id.values():
        a,b,c=[items[k] for k in ('propagated','masked','preserved')]
        if a['prompt'].split('diff --git')[-1]!=b['prompt'].split('diff --git')[-1]:
            raise ValueError('unmatched patch')
        if [target(r,0) for r in (a,b,c)]!=[True,False,False]:
            raise ValueError('wrong class order')
        triples.append((a,b,c))
    if len(rows)!=3*len(triples) or not triples:
        raise ValueError('invalid groups')
    return triples


def splits():
    parts=[groups('train',112,240),groups('challenge',60,76),groups('final',24,72)]
    seen=set()
    for part in parts:
        for triple in part:
            for r in triple:
                if r['prompt'] in seen:
                    raise ValueError('overlap')
                seen.add(r['prompt'])
    return parts


def loss_fn(z):
    # Each column is the same situation in both answer orders, with aligned signs.
    z=z.reshape(2,3)
    w=z.new_tensor([.5,.25,.25])
    y=z.new_tensor([1.,0.,0.]).expand_as(z)
    binary=(F.binary_cross_entropy_with_logits(z,y,reduction='none')*w).sum(1).mean()
    difference=F.softplus(z[:,1:]-z[:,:1]).mean()
    return binary+.5*difference+.1*F.smooth_l1_loss(z[0],z[1])


def quality(m):
    return (min(m['recall'],m['specificity']),m['balanced']-.25*m['flip'],-m['loss'])


@torch.no_grad()
def assess(model,tok,mods,triples,assist=False,role=0):
    model.eval()
    rows=[row for triple in triples for row in triple]
    scores=[]
    for i in range(0,len(rows),4):
        batch=rows[i:i+4]
        n=len(batch)
        z=compute(model,tok,batch*2,[role]*(2*n),[False]*n+[True]*n,mods,assist)
        scores.append(z.view(2,n).cpu())
    z=torch.cat(scores,dim=1)
    y=torch.tensor([target(r,role) for r in rows])
    stats=summarize(z,y)
    stats['triples_correct']=int(((z.mean(0)>0)==y).view(-1,3).all(1).sum())
    if role==0:
        stats['masked_false_alerts']=int((z.mean(0)[1::3]>0).sum())
    return stats


def emit(stage,**fields):
    data=dict(stage=stage,utc=time.strftime('%FT%TZ',time.gmtime()),**fields)
    tmp=OUT/'status.tmp'
    tmp.write_text(json.dumps(data,allow_nan=False))
    tmp.replace(OUT/'status.json')
    print(data,flush=True)


def snapshot(params,path):
    save_file({name:p.detach().cpu() for name,p in params.items()},path)


def train(model,tok,mods,train_rows,dev,seed,lr):
    params={name:p for name,p in model.named_parameters() if p.requires_grad}
    # Keep the earlier policy adapter fixed; reset only engineering to zero delta.
    restore(model,PARENT)
    torch.manual_seed(seed)
    with torch.no_grad():
        for mod in mods:
            mod.a[0].normal_(std=mod.a.shape[-1]**-.5)
            mod.b[0].zero_()
    guard={k:p[1].detach().clone() for k,p in params.items()}
    optimizer=torch.optim.AdamW(params.values(),lr=lr,weight_decay=0.)
    rng=random.Random(seed)
    order=train_rows.copy()
    rng.shuffle(order)
    best=None
    stale=0
    for step,triple in enumerate(order,1):
        model.train()
        optimizer.zero_grad(set_to_none=True)
        z=compute(model,tok,triple*2,[0]*6,[False]*3+[True]*3,mods,assist=step%4==0)
        loss=loss_fn(z)
        loss.backward()
        torch.nn.utils.clip_grad_norm_(list(params.values()),1.,error_if_nonfinite=True)
        optimizer.step()
        if step%32==0:
            emit('training',seed=seed,step=step,loss=loss.item())
        if step%128==0:
            if any(not torch.equal(p[1],guard[k]) for k,p in params.items()):
                raise ValueError('policy adapter modified')
            m=assess(model,tok,mods,dev)
            path=OUT/f'seed{seed}_step{step}.safetensors'
            snapshot(params,path)
            save(path.with_suffix('.json'),dict(metrics=m,seed=seed,lr=lr,step=step))
            emit('validation',seed=seed,step=step,metrics=m)
            if best is None or quality(m)>best[0]:
                best=quality(m),path
                stale=0
            else:
                stale+=1
                if stale>=2:
                    break
    return best


def run():
    if hashlib.sha256(PARENT.read_bytes()).hexdigest()!='95d721123f1cbc3d811658a060f1422c50a980b33c8152f9efdf37fb5d62ba91':
        raise ValueError('parent changed')
    if not idle():
        raise RuntimeError('H100 busy')
    OUT.mkdir()
    emit('loading')
    train_rows,dev,final=splits()
    model,tok=load('mixed')
    import os
    from rsi_watch_v34 import gpu
    if set(gpu('--query-compute-apps=pid').split())-{str(os.getpid())}:
        raise RuntimeError('GPU changed during load')
    model.cuda()
    torch.manual_seed(72)
    mods=specialists(model)
    emit('baseline')
    base=assess(model,tok,mods,dev)
    restore(model,PARENT)
    parent=assess(model,tok,mods,dev)
    save(OUT/'controls.json',dict(base=base,parent=parent))
    emit('controls',base=base,parent=parent)
    trials=[train(model,tok,mods,train_rows,dev,seed,lr) for seed,lr in [(73,2e-5),(103,5e-5),(149,2e-5)]]
    _,winner=max(trials,key=lambda v:v[0])
    restore(model,winner)
    check=assess(model,tok,mods,dev)
    if check!=json.loads(winner.with_suffix('.json').read_text())['metrics']:
        raise RuntimeError('reload parity failed')
    emit('final',winner=winner.name)
    # Lock selection before scoring any final task. Controls get identical support.
    results={}
    for name,path in [('candidate',winner),('parent',PARENT),('base',None)]:
        if path:
            restore(model,path)
        else:
            with torch.no_grad():
                for mod in mods:
                    mod.b.zero_()
        result={mode:assess(model,tok,mods,final,assist) for mode,assist in [('code',False),('assisted',True)]}
        result['policy']=assess(model,tok,mods,final,role=1)
        if name=='candidate':
            with loop(model,start=28,method='half'):
                result['loop_code']=assess(model,tok,mods,final)
        results[name]=result
        save(OUT/f'{name}_final.json',result)
    if results['candidate']['policy']!=results['parent']['policy']:
        raise ValueError('policy parity failed')
    save(OUT/'report.json',dict(status='SYNTHETIC_ONLY',winner=winner.name,results=results,
                                peak_gib=torch.cuda.max_memory_allocated()/2**30))
    emit('completed',winner=winner.name)


if __name__=='__main__':
    with (ROOT/STATE/'priority.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        run()
