"""CPU paired depth experiment. Never promotes. Run from lappi-pr-data."""
import json
import time
import numpy as np
import torch
from torch import nn
from torch.nn import functional as F
from sklearn.model_selection import GroupKFold
from lappi_blend import EXP, calibration
from lappi_dual import data, report, diff_sha256
from lappi_structrank import ROOT, SIDES, diff, features, metrics, read, groups, load_jsonl

OUT = EXP/'recurrent_triage_v1'


class Triage(nn.Module):
    def __init__(self, mean, scale, depth, width=32, untied=False):
        super().__init__()
        if depth not in (1,2) or mean.shape!=(234,) or scale.shape!=mean.shape:
            raise ValueError('invalid layout or depth')
        self.depth = depth
        self.register_buffer('mean',mean)
        self.register_buffer('scale',scale.clamp_min(.05))
        self.summary = nn.Linear(27,width)
        self.lines = nn.Linear(69,width)
        self.roles = nn.Parameter(torch.randn(4,width)*.02)
        self.block = nn.TransformerEncoderLayer(width,4,2*width,dropout=0.,batch_first=True,
                                                activation='gelu',norm_first=True)
        self.gate = nn.Parameter(torch.full((width,),-1.))
        self.norm = nn.LayerNorm(width)
        self.heads = nn.Linear(width,3)  # absolute risk, specialist routing, relative risk
        # Same initial function and training batches; the extra block can diverge after step one.
        if untied:
            import copy
            if depth!=2:
                raise ValueError('untied control requires depth two')
            self.second = copy.deepcopy(self.block)

    def forward(self, x):
        z = ((x-self.mean)/self.scale).clamp(-6,6)
        summary = self.summary(torch.cat([z[:,:18],z[:,-9:]],1))
        lines = self.lines(z[:,18:-9].reshape(-1,3,69))
        anchor = torch.cat([summary[:,None],lines],1)+self.roles
        state = anchor
        for i in range(self.depth):
            block = self.block if not i else getattr(self,'second',self.block)
            state = torch.lerp(anchor,block(state),self.gate.sigmoid())
        return self.heads(self.norm(state[:,0]))


def encode(singles,pairs):
    x,_,rule,y = data(singles)
    docs = {diff(r['context']):v for r,v in zip(singles,x,strict=True)}
    for r in pairs:
        for k in SIDES:
            patch = diff(r[k])
            if patch not in docs:
                docs[patch] = features('\n## diff\n'+patch)
    index = {k:i for i,k in enumerate(docs)}
    one = [index[diff(r['context'])] for r in singles]
    two = [[index[diff(r[k])] for k in SIDES] for r in pairs]
    x = torch.tensor(np.stack(list(docs.values())),dtype=torch.float32)
    if not torch.isfinite(x).all():
        raise ValueError('nonfinite inputs')
    return x,torch.tensor(one),torch.tensor(y,dtype=torch.float32),torch.tensor(two),rule


def load_splits():
    pairs = read('train')
    cal_pairs,cal = calibration()
    if groups([ROOT/'train.jsonl',ROOT/'pairwise_ranking/train.jsonl']) & groups([ROOT/'calibration.jsonl',ROOT/'pairwise_ranking_rsi_r1/calibration.jsonl']):
        raise ValueError('group overlap')
    seen = {diff_sha256(diff(r['context'])) for r in cal}
    seen.update(diff_sha256(diff(r[k])) for r in cal_pairs for k in SIDES)
    unique, conflicts = {},set()
    for r in load_jsonl(ROOT/'train.jsonl'):
        key = diff_sha256(diff(r['context']))
        prev = unique.setdefault(key,r)
        if any(prev[k]!=r[k] for k in ('repo','gold_option','touches_security')):
            conflicts.add(key)
    if seen & (set(unique)|{diff_sha256(diff(r[k])) for r in pairs for k in SIDES}):
        raise ValueError('patch overlap')
    return [r for k,r in unique.items() if k not in conflicts],pairs,cal,cal_pairs


def objective(logits, one, labels, two):
    # Never turn a relative preference into an absolute defect label.
    losses = F.binary_cross_entropy_with_logits(logits[one,:2],labels,reduction='none').mean(0)
    rank = logits[two,2]
    return losses[0]+.5*losses[1]+.5*F.softplus(rank[:,0]-rank[:,1]).mean()


def train_fold(split, tr, held, pair_tr, pair_held, depth, seed, untied=False):
    x,one,y,two,_ = split
    ids = torch.unique(torch.cat([one[tr],two[pair_tr].flatten()]))
    if torch.isin(torch.cat([one[held],two[pair_held].flatten()]),ids).any():
        raise ValueError('cross-repository duplicates')
    torch.manual_seed(seed)
    model = Triage(x[ids].mean(0),x[ids].std(0),depth,untied=untied)
    opt = torch.optim.AdamW(model.parameters(),lr=.002,weight_decay=.02)
    best,stale = float('inf'),0
    for epoch in range(1,31):
        model.train()
        for a,b in zip(tr[torch.randperm(len(tr))].chunk(10),pair_tr[torch.randperm(len(pair_tr))].chunk(10),strict=True):
            take,rev = torch.unique(torch.cat([one[a],two[b].flatten()]),return_inverse=True)
            loss = objective(model(x[take]),rev[:len(a)],y[a],rev[len(a):].view(-1,2))
            opt.zero_grad(set_to_none=True)
            loss.backward()
            nn.utils.clip_grad_norm_(model.parameters(),1.,error_if_nonfinite=True)
            opt.step()
        with torch.no_grad():
            value = objective(model.eval()(x),one[held],y[held],two[pair_held]).item()
        if not np.isfinite(value):
            raise ValueError('invalid validation loss')
        if value < best-.0001:
            best,stale = value,0
            saved = (epoch,{k:v.detach().clone() for k,v in model.state_dict().items()})
        else:
            stale += 1
            if stale==4:
                break
    model.load_state_dict(saved[1])
    return model.eval(),saved[0]


def compare(train,pairs,cal,cal_pairs,out,seed=42,arms=('one','tied','untied')):
    train_set = encode(train,pairs)
    x,one,y,two,rule = encode(cal,cal_pairs)
    repos = np.array([r['repo'].lower() for r in train])
    pair_repos = np.array([r['repo'].lower() for r in pairs])
    if not set(pair_repos)<=set(repos):
        raise ValueError('unassigned pair repositories')
    folds = []
    for a,b in GroupKFold(5).split(repos,groups=repos):
        val = np.isin(pair_repos,repos[b])
        if not val.any() or val.all():
            raise ValueError('empty pair split')
        folds.append(tuple(torch.tensor(i) for i in (a,b,np.where(~val)[0],np.where(val)[0])))
    out.mkdir()
    results = {}
    for arm in arms:
        depth = 1 if arm=='one' else 2
        untied = arm=='untied'
        start = time.monotonic()
        models,epochs = [],[]
        for i,fold in enumerate(folds):
            model,epoch = train_fold(train_set,*fold,depth,seed+i,untied)
            models.append(model)
            epochs.append(epoch)
        path = out/f'{arm}.pt'
        torch.save(dict(depth=depth,untied=untied,seed=seed,states=[m.state_dict() for m in models]),path)
        elapsed = time.monotonic()-start
        with torch.no_grad():
            original = torch.stack([m(x) for m in models]).mean(0)
            saved = torch.load(path,map_location='cpu',weights_only=True)
            models = [Triage(s['mean'],s['scale'],saved['depth'],untied=saved['untied']).eval() for s in saved['states']]
            for m,state in zip(models,saved['states'],strict=True):
                m.load_state_dict(state)
            start = time.monotonic()
            logits = torch.stack([m(x) for m in models]).mean(0)
            inference = time.monotonic()-start
            torch.testing.assert_close(logits,original,rtol=0,atol=0)
            p = logits[one,:2].sigmoid().double().numpy()
            margins = logits[two[:,1],2]-logits[two[:,0],2]
            results[arm] = dict(train_s=elapsed,batch_inference_s=inference,epochs=epochs,
                                  parameters_per_fold=sum(v.numel() for v in model.parameters()),
                                  ranking=metrics(cal_pairs,margins.numpy()),
                                  decisions=report(y.numpy(),p,rule,.5),bytes=path.stat().st_size)
            print(seed, arm, results[arm],flush=True)
    (out/'diagnostic.json').write_text(json.dumps(dict(arms=results,status='SHADOW_ONLY'),indent=2,allow_nan=False))
    return results


if __name__=='__main__':
    torch.set_num_threads(3)
    dest = EXP/'recurrent_triage_replicates'
    dest.mkdir()
    splits = load_splits()
    for seed in (42,101,202):
        compare(*splits,dest/str(seed),seed)
