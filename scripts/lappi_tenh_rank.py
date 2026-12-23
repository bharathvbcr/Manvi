"""Cheap outcome ranking on cached features. Freeze selection before historical audit."""
from collections import Counter,defaultdict
import json
import math
import torch
from torch import nn
from torch.nn import functional as F
from safetensors.torch import load_file,save_file
from lappi_tenh_bank import DIR,data,save


def bank(kind,n,sha):
    folder=DIR/kind
    meta=json.loads((folder/'done.json').read_text())
    if (meta['kind'],meta['sha'],meta['n'])!=(kind,sha,n):
        raise ValueError('stale bank')
    x=torch.empty(n,3,meta['dim'])
    counts=torch.zeros(n,dtype=torch.long)
    for file in sorted(folder.glob('*.safetensors')):
        part=load_file(file)
        i=part['indices']
        if i.min()<0 or i.max()>=n or not torch.isfinite(part['features']).all():
            raise ValueError('invalid cache')
        counts.index_add_(0,i,torch.ones_like(i))
        x[i]=part['features']
    if not (counts==1).all():
        raise ValueError('incomplete or overlapping cache')
    return x


def subset(rows,split,kind='attempt'):
    return [r for r in rows if r['split']==split and r['kind']==kind]


def weights(rows,balanced):
    counts=Counter(r['task'] for r in rows)
    sizes=Counter(repo for repo,t in {(r['repo'],r['task']) for r in rows})
    w=torch.tensor([1/(counts[r['task']]*math.sqrt(sizes[r['repo']])) for r in rows]) if balanced else torch.ones(len(rows))
    return w/w.mean()


def scores(rows,gaps):
    if len(rows)!=len(gaps) or not len(rows) or not torch.isfinite(gaps).all():
        raise ValueError('invalid margins')
    win=(gaps>0).float()+.5*(gaps==0).float()
    def group(key):
        buckets=defaultdict(list)
        for r,w in zip(rows,win.tolist(),strict=True):
            buckets[r[key]].append(w)
        return torch.tensor([sum(v)/len(v) for _,v in sorted(buckets.items())])
    t=group('task')
    sample=torch.randint(len(t),(2000,len(t)),generator=torch.Generator().manual_seed(42))
    return dict(n=len(rows),tasks=len(t),acc=win.mean().item(),task_macro=t.mean().item(),
                repo_macro=group('repo').mean().item(),loss=F.softplus(-gaps).mean().item(),
                task_ci=torch.quantile(t[sample].mean(1),torch.tensor([.025,.975])).tolist())


def fit(x,rows,seed,balanced):
    torch.manual_seed(seed)
    tr,dev=subset(rows,'train'),subset(rows,'dev')
    ids=torch.tensor([r['idx'] for r in tr])
    val=torch.tensor([r['idx'] for r in dev])
    # Score each implementation separately. Swapping the two reverses the margin exactly.
    head=nn.Linear(x.shape[1],1,bias=False)
    opt=torch.optim.AdamW(head.parameters(),lr=.0004,weight_decay=.1)
    w=weights(tr,balanced)
    best=None
    for epoch in range(1,17):
        for ix in torch.randperm(len(ids)).split(128):
            a,b=ids[ix].T
            margin=head(x[a]-x[b]).flatten()
            loss=(F.softplus(-margin)*w[ix]).mean()
            opt.zero_grad(set_to_none=True)
            loss.backward()
            nn.utils.clip_grad_norm_(head.parameters(),1.,error_if_nonfinite=True)
            opt.step()
        with torch.no_grad():
            a,b=val.T
            result=scores(dev,head(x[a]-x[b]).flatten())
            key=result['task_macro']-.15*result['loss']
            if best is None or key>best[0]:
                best=(key,epoch,head.weight.detach().clone(),result)
            elif epoch-best[1]>=3:
                break
    return best


def run(kind):
    torch.set_num_threads(3)
    docs,rows,sha=data()
    z=bank(kind,len(docs),sha)
    train_ids=torch.tensor([r['idx'] for r in subset(rows,'train')]).unique()
    out=DIR/(kind+'_probes')
    out.mkdir()
    variants={}
    for tap in (0,1,2,3):
        x=z[:,tap] if tap<3 else z.flatten(1)
        std=x[train_ids].std(0).clamp_min(.0001)
        x=x/std
        for balanced in (False,True):
            name=f'tap{tap}_balanced{int(balanced)}'
            trials=[fit(x,rows,s,balanced) for s in (42,103,149)]
            weight=torch.stack([t[2] for t in trials]).mean(0).flatten()/std
            val=subset(rows,'dev')
            a,b=torch.tensor([r['idx'] for r in val]).T
            dev=scores(val,((x[a]-x[b])*std)@weight)
            variants[name]=dict(dev=dev,epochs=[t[1] for t in trials],tap=tap,balanced=balanced)
            save_file({'weight':weight.contiguous()},out/(name+'.safetensors'))
            print(kind,name,dev,flush=True)
    name=max(variants,key=lambda k:variants[k]['dev']['task_macro']-.15*variants[k]['dev']['loss'])
    save(out/'selection.json',dict(selected=name,variants=variants,sha=sha))
    tap=variants[name]['tap']
    x=z[:,tap] if tap<3 else z.flatten(1)
    weight=load_file(out/(name+'.safetensors'))['weight']
    predictions=x@weight
    result=dict(selected=name,scope='historical calibration only; not a promotion',sha=sha)
    for domain in ('attempt','owner'):
        audit=subset(rows,'audit',domain)
        a,b=torch.tensor([r['idx'] for r in audit]).T
        result[domain]=scores(audit,predictions[a]-predictions[b])
        result[domain+'_size']=scores(audit,torch.tensor([math.log(len(docs[j])/len(docs[i])) for i,j in zip(a,b)]))
    save(out/'audit.json',result)
    print(result)


if __name__=='__main__':
    import sys
    run(sys.argv[1])
