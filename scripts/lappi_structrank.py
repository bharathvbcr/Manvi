"""CPU pair comparator. Select on group-held-out training folds; lock before external evaluation."""
from collections import Counter
from functools import lru_cache
import hashlib
import json
import re
import sys

import joblib
import numpy as np
from sklearn.ensemble import ExtraTreesClassifier, HistGradientBoostingClassifier
from sklearn.linear_model import LogisticRegression
from sklearn.model_selection import GroupKFold
from sklearn.pipeline import make_pipeline
from sklearn.preprocessing import StandardScaler

from lappi_blend import ROOT, WORK, groups
from train_dpo_hard_errors import load_jsonl

DATA = ROOT / 'pairwise_ranking'
OUT = WORK / 'structrank'
SIDES = ('better_context', 'worse_context')


def diff(text):
    _, sep, patch = text.partition('\n## diff\n')
    if not sep or not patch.strip():
        raise ValueError('missing patch')
    return patch.strip()


@lru_cache(maxsize=5000)
def features(text):
    # Exclude titles, repository names, index hashes, hunk offsets and source annotations.
    paths, added, removed, context = [], [], [], []
    hunks = 0
    for line in diff(text).splitlines():
        if line.startswith('diff --git '):
            paths.append(line.split(' b/')[-1].lower())
        elif line.startswith('@@'):
            hunks += 1
        elif line.startswith('+') and not line.startswith('+++ '):
            added.append(line[1:])
        elif line.startswith('-') and not line.startswith('--- '):
            removed.append(line[1:])
        elif line.startswith(' '):
            context.append(line[1:])
    a, d = len(added), len(removed)
    files = len(paths)
    out = [files, hunks, len(context), (a+d)/max(files, 1), (a+d)/max(1,hunks),
           abs(a-d), a/(1+a+d), min(a,d)/(1+max(a,d)), len({p.rpartition('/')[0] for p in paths}),
           len({p.rpartition('.')[-1] for p in paths})]
    for pat in ('test|spec|fixture|mock', 'doc|readme|example|changelog', 'lock|vendor|generated|dist/', 'config|toml|json|yml|yaml'):
        n = sum(bool(re.search(pat, p)) for p in paths)
        out.extend([n, n/max(files,1)])
    tokens = []
    for lines in (added, removed, context):
        blob = '\n'.join(lines)
        words = Counter(re.findall(r'[A-Za-z_]\w*', blob))
        tokens.append(words)
        n = max(1,len(lines))
        out.extend([len(lines), len(blob), len(blob)/n, max(map(len,lines),default=0),
                    len(words), len(words)/(1+sum(words.values())), len(set(lines))/n])
        for count in [sum(not s.strip() for s in lines), sum(s.strip().startswith(('//','#','/*','*')) for s in lines),
                      sum(len(s)>100 for s in lines), sum('\t' in s for s in lines),
                      *[blob.count(t) for t in ('if ', 'else', 'return', 'err', 'assert', 'test', 'TODO', 'import',
                                               'null', 'nil', 'panic', 'unwrap', 'try', 'catch', 'false', 'true',
                                               '(', '=', '!', ':', '"', '/', '.', '{', '&&', '||', '==')]]:
            out.extend([count,count/n])
    for x,y in ((0,1),(0,2),(1,2)):
        overlap = sum((tokens[x]&tokens[y]).values())
        out.extend([overlap, overlap/(1+sum(tokens[x].values())), overlap/(1+sum(tokens[y].values()))])
    return np.log1p(out)


def matrix(rows):
    return np.stack([features(r[SIDES[0]])-features(r[SIDES[1]]) for r in rows])


def read(split):
    path = DATA / (split+'.jsonl')
    groups([path])
    return load_jsonl(path)


def keys(rows):
    return [{r[k] for r in rows} for k in ('group_key','repo')] + [
        {hashlib.sha256(diff(r[k]).encode()).digest() for r in rows for k in SIDES}]


def fit(model,x):
    return model.fit(np.vstack([x,-x]), np.repeat([1,0],len(x)))


def score(model,x):
    return (model.predict_proba(x)[:,1]-model.predict_proba(-x)[:,1])/2


def metrics(rows, margins):
    wins = (margins>0).astype(float)+.5*(margins==0)
    def breakdown(key):
        vals = np.array([r[key] for r in rows])
        return [(int(sum(vals==v)),float(wins[vals==v].mean())) for v in sorted(set(vals))]
    repo = breakdown('repo')
    return dict(n=len(rows),accuracy=float(wins.mean()),repo_macro=float(np.mean([v for _,v in repo])),
                repos=repo,group_macro=float(np.mean([v for _,v in breakdown('group_key')])),
                types=dict(zip(sorted({r['pair_type'] for r in rows}),breakdown('pair_type'))))


def train():
    rows = read('train')
    x = matrix(rows)
    cv = list(GroupKFold(5).split(x, groups=[r['repo'] for r in rows]))
    models = dict(linear=make_pipeline(StandardScaler(with_mean=False), LogisticRegression(C=.01,max_iter=500)),
                  trees=ExtraTreesClassifier(n_estimators=240,min_samples_leaf=3,random_state=42,n_jobs=3),
                  boost=HistGradientBoostingClassifier(max_iter=110,max_leaf_nodes=9,l2_regularization=2,random_state=42))
    oof = {}
    for name,model in models.items():
        pred = np.zeros(len(rows))
        for i,j in cv:
            pred[j] = score(fit(model,x[i]),x[j])
        oof[name] = pred
    oof['mean'] = np.mean(list(oof.values()),axis=0)
    reports = {k:metrics(rows,v) for k,v in oof.items()}
    for k,r in reports.items():
        print(k, r['accuracy'],r['repo_macro'],r['types'])
    best = max(reports,key=lambda k: reports[k]['accuracy']+reports[k]['repo_macro'])
    chosen = [fit(m,x) for k,m in models.items() if k==best or best=='mean']
    OUT.mkdir()
    joblib.dump(chosen,OUT/'model.joblib',compress=3)
    (OUT/'cv.json').write_text(json.dumps(dict(selected=best,metrics=reports),indent=2))
    print('locked:',best)


def evaluate(split):
    rows = read(split)
    held = keys(rows)
    for other in (['train','calibration'] if split=='test' else ['train']):
        overlap = [len(p&q) for p,q in zip(held,keys(read(other)))]
        print('overlap groups/repos/patches',other,overlap)
        if overlap[0] or overlap[2] or (split=='test' and overlap[1]):
            raise ValueError('overlap')
    models = joblib.load(OUT/'model.joblib')
    x = matrix(rows)
    margins = np.mean([score(m,x) for m in models],axis=0)
    if not np.isfinite(margins).all() or not np.array_equal(-margins,np.mean([score(m,-x) for m in models],axis=0)):
        raise ValueError('invalid comparator')
    report = metrics(rows,margins)
    with (OUT/(split+'.json')).open('x') as out:
        json.dump(report,out,allow_nan=False)
    print(report)


if __name__ == '__main__':
    mode, = sys.argv[1:]
    if mode=='train':
        train()
    elif mode in ('calibration','test'):
        evaluate(mode)
    else:
        raise SystemExit('invalid mode')
