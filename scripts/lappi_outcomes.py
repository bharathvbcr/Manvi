"""Repository-disjoint comparison of resolved vs failed attempts at the same task. No auto-merge."""
from collections import Counter, defaultdict
import gzip
import json
from pathlib import Path
import random
import sys
import time

import joblib
import numpy as np
from sklearn.ensemble import ExtraTreesClassifier, HistGradientBoostingClassifier
from lappi_structrank import ROOT, WORK, SIDES, diff, features, read, metrics, score, load_jsonl
sys.path.insert(0, str(Path('tools/pipeline/v3').resolve()))
from schema import diff_sha256, is_permissive_license

OUT = WORK/'outcomes'


def parse(row):
    if (row['source'] != 'mswe_attempt' or row['split'] != 'train' or row.get('is_private',False) is not False
            or not is_permissive_license(row['licence']) or row['group_key']!='repo:'+row['repo'].lower()):
        raise ValueError('untrusted source')
    _, _, body = row['text'].partition('\n')
    ctx, sep, label = body.partition('\n\n<|verdict|>')
    if not sep or label != row['outcome']+'<|end_pr|>' or '<|' in ctx or '## review_signal' in ctx:
        raise ValueError('invalid context')
    return diff(ctx), {'clean':1,'likely_defect':0}[row['outcome']]


def candidates():
    blocked, held = set(), set()
    for s in ('calibration','test'):
        for r in read(s):
            blocked.add(r['repo'].lower())
            held.update(diff_sha256(diff(r[k])) for k in SIDES)
    for path in [ROOT/'calibration.jsonl', *ROOT.glob('test_*.jsonl')]:
        for r in load_jsonl(path):
            blocked.add(r['repo'].lower())
            held.add(diff_sha256(diff(r['context'])))
    tasks = defaultdict(lambda: (dict(),dict()))
    seen = defaultdict(set)
    rows = 0
    for path in sorted((ROOT/'stage1_cpt').glob('*.jsonl.gz')):
        with gzip.open(path) as stream:
            for line in stream:
                if b'mswe_attempt' not in line[:260]:
                    continue
                r = json.loads(line)
                if r['source']!='mswe_attempt':
                    continue
                patch, label = parse(r)
                rows += 1
                key = diff_sha256(patch)
                if r['repo'].lower() in blocked or key in held:
                    continue
                task = (r['repo'], r['id'].rsplit(':',1)[0])
                seen[key].add((task,label))
                tasks[task][label][key] = patch
    rng = random.Random(42)
    pairs = []
    for (repo,task),(bad,good) in sorted(tasks.items()):
        sides = [[p for k,p in side.items() if len(seen[k])==1] for side in (good,bad)]
        if not all(sides):
            continue
        # Cap influence per task, including tasks with many near-identical failed edits.
        for side in sides:
            rng.shuffle(side)
        a,b = sides
        for i in rng.sample(range(len(a)*len(b)),min(len(a)*len(b),24)):
            pairs.append((repo,task,a[i%len(a)],b[i//len(a)]))
    print('attempts',rows,'tasks',len(tasks),'matched',len({r[1] for r in pairs}),'pairs',len(pairs))
    if len(pairs)<100:
        raise ValueError('insufficient clean training pairs')
    return pairs


def vector(patch):
    return features('\n## diff\n'+patch)


def fit_comparator(x,weights):
    models = [ExtraTreesClassifier(n_estimators=240,min_samples_leaf=4,max_features='sqrt',random_state=42,n_jobs=3),
              HistGradientBoostingClassifier(max_iter=100,learning_rate=.06,max_leaf_nodes=9,l2_regularization=4,early_stopping=False,random_state=42)]
    xx = np.vstack([x,-x])
    for model in models:
        model.fit(xx,np.repeat([1,0],len(x)),sample_weight=np.tile(weights/weights.mean(),2))
    return models


def predict(models,x):
    return np.mean([score(m,x) for m in models],axis=0)


def main():
    start = time.monotonic()
    train = candidates()
    x = np.stack([vector(a)-vector(b) for _,_,a,b in train])
    repo = np.array([r[0] for r in train])
    tasks = Counter(r[1] for r in train)
    repo_tasks = Counter(r for r,t in set((r,t) for r,t,_,_ in train))
    weights = np.array([1/(tasks[t]*np.sqrt(repo_tasks[r])) for r,t,_,_ in train])
    oof = np.full(len(x),np.nan)
    for key in sorted(set(repo)):
        mask = repo==key
        oof[mask] = predict(fit_comparator(x[~mask],weights[~mask]),x[mask])
    if not np.isfinite(oof).all():
        raise ValueError('incomplete cross-validation')
    wins = (oof>0)+.5*(oof==0)
    report = dict(n=len(x), tasks=len(tasks), repos=len(repo_tasks), leave_repo_out=float(wins.mean()),
                  macro=float(np.mean([wins[repo==k].mean() for k in set(repo)])))
    print(report)
    models = fit_comparator(x,weights)
    OUT.mkdir()
    joblib.dump(models,OUT/'model.joblib',compress=3)
    # No gold-author vs agent comparisons for the primary metric.
    cal = [r for r in read('calibration') if r['pair_type']=='mswe_pair' and r['better_id'].startswith('mswe:')]
    if not cal or any(r['better_id'].rsplit(':',1)[0]!=r['worse_id'].rsplit(':',1)[0] for r in cal):
        raise ValueError('unmatched tasks')
    xx = np.stack([vector(diff(r[SIDES[0]]))-vector(diff(r[SIDES[1]])) for r in cal])
    z = predict(models,xx)
    np.testing.assert_allclose(-z,predict(joblib.load(OUT/'model.joblib'),-xx),rtol=0,atol=1e-12)
    report['calibration'] = metrics(cal,z)
    report['size_control'] = metrics(cal,np.array([len(diff(r[SIDES[1]]))-len(diff(r[SIDES[0]])) for r in cal]))
    report['seconds'] = time.monotonic()-start
    print(report)
    (OUT/'report.json').write_text(json.dumps(report,indent=2,allow_nan=False))


if __name__=='__main__':
    main()
