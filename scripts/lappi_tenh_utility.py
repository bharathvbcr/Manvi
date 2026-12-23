"""Mixed 27B independent patch utilities. No answer letters or generated text. Shadow only."""
from collections import defaultdict
import json
import random
import sys
import time
import torch
from torch.nn import functional as F
from safetensors.torch import save_file,load_file
from lappi_q38 import specialists,route
from lappi_tenh_bank import DIR,cuda_model,pack,tokenize,data,emit,save
from lappi_tenh_rank import subset,scores


def schedule(rows,seed):
    buckets=defaultdict(list)
    for r in rows:
        buckets[r['task']].append(r)
    rng=random.Random(seed)
    for bucket in buckets.values():
        rng.shuffle(bucket)
    result=[]
    for i in range(24):
        batch=[b[i] for b in buckets.values() if i<len(b)]
        rng.shuffle(batch)
        result.extend(batch)
    return result


def unique(batch):
    ids=torch.tensor([r['idx'] for r in batch])
    take,rev=torch.unique(ids.flatten(),return_inverse=True)
    return take.tolist(),rev.reshape(-1,2)


def run(name,seed,lr,cap):
    torch.manual_seed(seed)
    docs,rows,sha=data()
    train=schedule(subset(rows,'train'),seed)
    dev=subset(rows,'dev')
    out=DIR/name
    out.mkdir()
    model,tok=cuda_model('mixed')
    ids,cut=tokenize(tok,docs,cap)
    # Same dual-adapter layout; only route 0 receives updates. The existing guard remains untouched.
    mods=specialists(model)
    params={k:p for k,p in model.named_parameters() if p.requires_grad}
    guard={k:p[1].detach().clone() for k,p in params.items()}
    head=torch.nn.Linear(model.config.hidden_size,1,bias=False,device='cuda',dtype=torch.float32)
    opt=torch.optim.AdamW([{'params':list(params.values()),'lr':lr},{'params':head.parameters(),'lr':.0002}],weight_decay=0.)
    save(out/'config.json',dict(seed=seed,lr=lr,cap=cap,clipped=cut,sha=sha,role=0,layers=8))

    def utility(indices):
        batch=pack(tok,[ids[k] for k in indices])
        route(mods,torch.zeros(len(indices),dtype=torch.long,device='cuda'))
        x=model.model(**batch,use_cache=False).last_hidden_state[:,-1].float()
        value=head(F.layer_norm(x,(x.shape[-1],))).flatten()
        if not torch.isfinite(value).all():
            raise FloatingPointError('invalid logits')
        return value

    @torch.no_grad()
    def evaluate(items):
        model.eval()
        # Keep scoring independent of pair order. One forward per distinct patch.
        ordered=sorted({k for r in items for k in r['idx']},key=lambda k:(len(ids[k]),k))
        pred=torch.empty(len(ids))
        for start in range(0,len(ordered),4):
            take=ordered[start:start+4]
            pred[take]=utility(take).cpu()
        a,b=torch.tensor([r['idx'] for r in items]).T
        return scores(items,pred[a]-pred[b])

    def checkpoint(step):
        if any(not torch.equal(p[1],guard[k]) for k,p in params.items()):
            raise ValueError('inactive adapter drift')
        m=evaluate(dev)
        file=out/f'step{step}.safetensors'
        tensors={k:p.detach().cpu() for k,p in params.items()}
        tensors['utility']=head.weight.detach().cpu()
        save_file(tensors,file)
        save(file.with_suffix('.json'),m)
        emit(name,step=step,metrics=m)
        return m['task_macro']-.15*m['loss'],file,m

    best=None
    stale=0
    start=time.monotonic()
    for step,first in enumerate(range(0,len(train),2),1):
        model.train()
        take,rev=unique(train[first:first+2])
        opt.zero_grad(set_to_none=True)
        vals=utility(take)[rev.to('cuda')]
        margin=vals[:,0]-vals[:,1]
        loss=F.softplus(-margin).mean()+.02*vals.square().mean()
        loss.backward()
        torch.nn.utils.clip_grad_norm_([*params.values(),*head.parameters()],1.,error_if_nonfinite=True)
        opt.step()
        if step%25==0:
            emit(name,step=step,total=(len(train)+1)//2,loss=loss.item(),elapsed=round(time.monotonic()-start))
        if step%250==0 or first+2>=len(train):
            trial=checkpoint(step)
            if best is None or trial[0]>best[0]+.001:
                best,stale=trial,0
            else:
                stale+=1
                if stale>=2:
                    break
    _,file,metrics=best
    save(out/'selection.json',dict(file=file.name,dev=metrics))
    saved=load_file(file)
    with torch.no_grad():
        for k,p in params.items():
            p.copy_(saved[k])
        head.weight.copy_(saved['utility'])
    if evaluate(dev)!=metrics:
        raise ValueError('reloaded score mismatch')
    result={domain:evaluate(subset(rows,'audit',domain)) for domain in ('attempt','owner')}
    result.update(status='SHADOW_ONLY',peak_gib=torch.cuda.max_memory_allocated()/2**30)
    save(out/'audit.json',result)
    emit(name,finished=True,**result)


if __name__=='__main__':
    name,seed,lr,cap=sys.argv[1:]
    if name not in ('utility_a','utility_b','utility_long'):
        raise ValueError(name)
    run(name,int(seed),float(lr),int(cap))
