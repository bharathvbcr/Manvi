"""Matched-seed recurrent triage report. Training and calibration only."""
import json
from statistics import mean, median
import time

import torch
from lappi_recurrent import Triage, EXP, load_splits, encode, report, metrics


def restore(path):
    obj = torch.load(path,map_location='cpu',weights_only=True)
    models = []
    for state in obj['states']:
        model = Triage(state['mean'],state['scale'],obj['depth'],untied=obj['untied'])
        model.load_state_dict(state)
        models.append(model.eval())
    if len(models)!=5:
        raise ValueError('missing fold')
    return models


@torch.inference_mode()
def latency(models,x):
    # No tokenization, feature extraction or network time. Warm model, one PR.
    measurements = []
    for i in range(110):
        row = x[i:i+1]
        start = time.perf_counter_ns()
        z = torch.stack([m(row) for m in models]).mean(0)
        elapsed = (time.perf_counter_ns()-start)/1e6
        if not torch.isfinite(z).all():
            raise ValueError('nonfinite prediction')
        if i>=10:
            measurements.append(elapsed)
    return dict(median_ms=median(measurements),p95_ms=sorted(measurements)[94])


def main():
    torch.set_num_threads(1)
    root = EXP/'recurrent_triage_replicates'
    seeds = (42,101,202)
    reports = [json.loads((root/str(seed)/'diagnostic.json').read_text())['arms'] for seed in seeds]
    train,train_pairs,singles,pairs = load_splits()
    known = {r['repo'].lower() for r in train+train_pairs}
    singles = [r for r in singles if r['repo'].lower() not in known]
    pairs = [r for r in pairs if r['repo'].lower() not in known]
    x,one,y,two,rule = encode(singles,pairs)
    result = {}
    for arm in ('one','tied','untied'):
        runs = [r[arm] for r in reports]
        summary = dict(seeds=seeds,params=runs[0]['parameters_per_fold'],size=runs[0]['bytes'],
                       train_seconds=mean(r['train_s'] for r in runs),
                       latency=latency(restore(root/'42'/f'{arm}.pt'),x))
        for family,key in [('ranking','accuracy'),('ranking','repo_macro'),('decisions','pr_roc_auc'),
                           ('decisions','pr_log_loss'),('decisions','routing_pr_auc')]:
            values = [r[family][key] for r in runs]
            summary[key] = dict(mean=mean(values),runs=values)
        summary['routing'] = [r['decisions']['combined'] for r in runs]
        subset = []
        with torch.no_grad():
            for seed in seeds:
                models = restore(root/str(seed)/f'{arm}.pt')
                pred = torch.stack([m(x) for m in models]).mean(0)
                decisions = report(y.numpy(),pred[one,:2].sigmoid().double().numpy(),rule,.5)
                gaps = pred[two[:,1],2]-pred[two[:,0],2]
                ranking = metrics(pairs,gaps.numpy())
                subset.append(dict(accuracy=ranking['accuracy'],macro=ranking['repo_macro'],
                                   auc=decisions['pr_roc_auc'],loss=decisions['pr_log_loss']))
        summary['unseen'] = {k:mean(s[k] for s in subset) for k in subset[0]}
        summary['unseen_counts'] = [len(singles),len(pairs)]
        result[arm] = summary
        print(arm,summary)
    (root/'summary.json').write_text(json.dumps(result,indent=2,allow_nan=False))


if __name__=='__main__':
    main()
