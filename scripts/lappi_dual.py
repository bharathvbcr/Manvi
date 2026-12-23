"""CPU joint PR triage and defensive security-review routing. No merge authority."""
import json
import sys
from pathlib import Path
import time

import joblib
import numpy as np
from sklearn.ensemble import ExtraTreesClassifier
from sklearn.feature_extraction.text import TfidfVectorizer
from sklearn.metrics import average_precision_score, roc_auc_score, log_loss
from sklearn.model_selection import GroupKFold
from sklearn.linear_model import LogisticRegression
from lappi_structrank import ROOT, OUT, diff, features, groups, load_jsonl
sys.path.insert(0, str(Path('tools/pipeline/v3').resolve()))
from schema import split_diff_by_file, file_priority, diff_sha256, MAX_CONTEXT_CHARS

DEST = OUT/'dual'


def inputs(patch):
    paths = [path for path,_ in split_diff_by_file(patch)]
    if not paths or 'unknown' in paths or not patch.startswith('diff --git '):
        raise ValueError('missing paths')
    return (features('\n## diff\n'+patch), ' '.join(paths), any(file_priority(p)[0]==0 for p in paths))


def combine(tree, vec, route, x, names):
    pr, sec = (col[:,1] for col in tree.predict_proba(x))
    path_score = route.predict_proba(vec.transform(names))[:,1]
    result = np.column_stack([pr, .5*(sec+path_score)])
    if not np.isfinite(result).all():
        raise ValueError('invalid scores')
    return result


def fit(x, names, y):
    # Joint trees share structure but have independent output distributions.
    tree = ExtraTreesClassifier(n_estimators=240,min_samples_leaf=3,n_jobs=3,random_state=42).fit(x,y)
    vec = TfidfVectorizer(analyzer='char_wb',ngram_range=(3,5),min_df=3,max_features=24000,sublinear_tf=True)
    route = LogisticRegression(C=5,max_iter=350).fit(vec.fit_transform(names),y[:,1])
    return tree,vec,route


def decide(scores, explicit, threshold, complete=True):
    if complete is not True or type(explicit) is not bool or not (0<threshold<=1) or not all(0<=s<=1 for s in scores):
        return dict(shadow=True,engineering='review',security='review',reason='insufficient_input')
    pr, sec = scores
    return dict(shadow=True, engineering='priority_review' if pr>=.5 else 'normal_review',
                security='review' if explicit or sec>=threshold else 'no_extra_signal',
                defect_score=float(pr),security_routing_score=float(sec))


def validate(rows):
    for r in rows:
        if type(r.get('touches_security')) is not bool or r.get('is_private') is not False or not r['repo']:
            raise ValueError('unsafe row')


def data(rows):
    validate(rows)
    x, names, rule = zip(*(inputs(diff(r['context'])) for r in rows))
    y = np.array([[{'clean':0,'likely_defect':1}[r['gold_option']],int(r['touches_security'])] for r in rows])
    return np.stack(x),np.array(names),np.array(rule),y


def counts(y, flags):
    return {name:int(np.sum((y==label)&(flags==flag))) for name,label,flag in
            [('tp',1,True),('fn',1,False),('fp',0,True),('tn',0,False)]}


def report(y, p, rule, threshold):
    return dict(n=len(y),pr_roc_auc=roc_auc_score(y[:,0],p[:,0]),pr_log_loss=log_loss(y[:,0],p[:,0]),
                routing_pr_auc=average_precision_score(y[:,1],p[:,1]),path_only=counts(y[:,1],rule),
                combined=counts(y[:,1],rule|(p[:,1]>=threshold)))


def main():
    start = time.monotonic()
    path = ROOT/'train.jsonl'
    against = [ROOT/f'{s}.jsonl' for s in ('calibration','test_owner','test_mswe_pairs','test_r1','test_owner_strict')]
    if groups([path]) & groups(against):
        raise ValueError('overlapping groups')
    rows = load_jsonl(path)
    validate(rows)
    unique, conflicts = {}, set()
    for r in rows:
        key = diff_sha256(diff(r['context']))
        previous = unique.setdefault(key,r)
        if any(previous[k]!=r[k] for k in ('repo','touches_security','gold_option')):
            conflicts.add(key)
    for file in against:
        if any(diff_sha256(diff(r['context'])) in unique for r in load_jsonl(file)):
            raise ValueError('overlapping patch')
    rows = [r for k,r in unique.items() if k not in conflicts]
    x,names,rule,y = data(rows)
    repos = np.array([r['repo'].lower() for r in rows])
    oof = np.full(y.shape,np.nan)
    for tr,va in GroupKFold(5).split(x,groups=repos):
        oof[va] = combine(*fit(x[tr],names[tr],y[tr]),x[va],names[va])
    if not np.isfinite(oof).all():
        raise ValueError('missing folds')
    # At most five percent extra review volume among unflagged train rows.
    threshold = float(np.quantile(oof[~rule,1],.95,method='higher'))
    models = fit(x,names,y)
    DEST.mkdir()
    file = DEST/'model.joblib'
    joblib.dump((models,threshold),file,compress=3)
    saved,t = joblib.load(file)
    np.testing.assert_allclose(combine(*models,x,names),combine(*saved,x,names),rtol=0,atol=1e-12)
    if t!=threshold:
        raise ValueError('threshold parity')
    summary = dict(training_repos=len(set(repos)),excluded_conflicts=len(conflicts),threshold=threshold,
                   oof=report(y,oof,rule,t),bytes=file.stat().st_size)
    cal = load_jsonl(against[0])
    for name, subset in [('calibration',cal),('unseen',[r for r in cal if r['repo'].lower() not in set(repos)])]:
        xx,nn,rr,yy = data(subset)
        summary[name] = report(yy,combine(*saved,xx,nn),rr,t)
    summary['seconds'] = time.monotonic()-start
    (DEST/'report.json').write_text(json.dumps(summary,indent=2,allow_nan=False))
    print(summary)


if __name__=='__main__':
    main()
