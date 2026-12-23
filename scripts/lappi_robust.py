"""Fit CPU experts with repository-held-out calibration, never loading test rows."""
from collections import Counter
import time
import numpy as np
from sklearn.metrics import roc_auc_score, average_precision_score, log_loss
from lappi_structrank import (OUT, ROOT, SIDES, GroupKFold, ExtraTreesClassifier, HistGradientBoostingClassifier,
                              LogisticRegression, diff, features, groups, load_jsonl, json, joblib, read, metrics)
from lappi_blend import calibration


def fit_predict(x, y, repo, idx, xx):
    counts = Counter(repo[idx])
    w = np.array([counts[k]**-.5 for k in repo[idx]])
    w /= w.mean()
    columns, fitted = [], []
    for weight in (None,w):
        for clf in (ExtraTreesClassifier(n_estimators=160, min_samples_leaf=3,n_jobs=3,random_state=42),
                    HistGradientBoostingClassifier(max_iter=100,learning_rate=.05,max_leaf_nodes=9,
                                                   l2_regularization=3,random_state=42)):
            clf.fit(x[idx], y[idx], sample_weight=weight)
            columns.append(clf.predict_proba(xx)[:,1])
            fitted.append(clf)
    return np.column_stack(columns), fitted


def main():
    start = time.monotonic()
    path = ROOT/'train.jsonl'
    if groups([path]) & groups([ROOT/'calibration.jsonl', ROOT/'pairwise_ranking/calibration.jsonl']):
        raise ValueError('training overlap')
    rows = load_jsonl(path)
    # Consistent binary labels only; a relative preference need not be a defect label.
    unique = {}
    for r in rows:
        key = diff(r['context'])
        info = (r['repo'], {'likely_defect':1,'clean':0}[r['gold_option']])
        if unique.setdefault(key,info) != info:
            raise ValueError('ambiguous patch')
    x = np.stack([features('\n## diff\n'+text) for text in unique])
    repo = np.array([v[0] for v in unique.values()])
    y = np.array([v[1] for v in unique.values()])
    oof = np.full((len(y),4),np.nan)
    for tr,va in GroupKFold(5).split(x,groups=repo):
        if set(repo[tr]) & set(repo[va]):
            raise ValueError('fold overlap')
        oof[va], _ = fit_predict(x,y,repo,tr,x[va])
    if not np.isfinite(oof).all():
        raise ValueError('missing fold')
    # Precommit the equal ensemble, then calibrate on out-of-fold training scores only.
    scale = LogisticRegression(C=10).fit(oof.mean(axis=1,keepdims=True),y)
    if scale.coef_[0,0] <= 0:
        raise ValueError('inverted score')
    _, fitted = fit_predict(x,y,repo,np.arange(len(y)),x[:1])
    out = OUT/'robust'
    out.mkdir()
    file = out/'model.joblib'
    joblib.dump((fitted,scale),file,compress=3)
    print('locked',len(x),len(set(repo)),file.stat().st_size,'bytes',round(time.monotonic()-start,1),'seconds')
    pairs, singles = calibration()
    held = sorted({r[k] for r in pairs for k in SIDES}|{r['context'] for r in singles})
    if set(unique) & {diff(t) for t in held}:
        raise ValueError('overlap')
    xx = np.stack([features(t) for t in held])
    def predict(bundle):
        models, cal = bundle
        raw = np.mean([m.predict_proba(xx)[:,1] for m in models],axis=0)
        return cal.predict_proba(raw[:,None])[:,1]
    p = predict((fitted,scale))
    np.testing.assert_allclose(p,predict(joblib.load(file)),rtol=0,atol=1e-12)
    pred = dict(zip(held,p))
    gaps = np.array([pred[r[SIDES[1]]]-pred[r[SIDES[0]]] for r in pairs])
    result = dict(pair=metrics(pairs,gaps),train_oof_auc=roc_auc_score(y,oof.mean(axis=1)))
    for name, subset in [('all',singles),('unseen_repo',[r for r in singles if r['repo'] not in set(repo)])]:
        target = [int(r['gold_option']=='likely_defect') for r in subset]
        q = [pred[r['context']] for r in subset]
        result[name]=dict(n=len(q),roc_auc=roc_auc_score(target,q),pr_auc=average_precision_score(target,q),
                          log_loss=log_loss(target,q))
    print(result)
    (out/'calibration.json').write_text(json.dumps(result,indent=2,allow_nan=False))


if __name__=='__main__':
    main()
