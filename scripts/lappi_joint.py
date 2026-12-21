"""Learn a scalar clean score from unique training PRs and pair endpoints, grouped by repo."""
from sklearn.feature_extraction.text import TfidfVectorizer
from sklearn.metrics import roc_auc_score
from lappi_structrank import (OUT, ROOT, SIDES, ExtraTreesClassifier, GroupKFold, HistGradientBoostingClassifier,
                              LogisticRegression, diff, features, groups, joblib, json, load_jsonl, metrics, np, read)
from lappi_blend import calibration, measure


def main():
    rows = read('train')
    singles_path = ROOT / 'train.jsonl'
    if groups([singles_path]) & groups([ROOT/'calibration.jsonl', ROOT/'pairwise_ranking/calibration.jsonl']):
        raise ValueError('group overlap')
    labels, repos, conflicts = {}, {}, set()
    def add(t, y, repo):
        if t in labels and (labels[t]!=y or repo!=repos[t]):
            conflicts.add(t)
        labels[t], repos[t] = y, repo
    for r in load_jsonl(singles_path):
        add(r['context'], {'clean':1, 'likely_defect':0}[r['gold_option']], r['repo'])
    for r in rows:
        for i,k in enumerate(SIDES):
            add(r[k],1-i,r['repo'])
    docs = sorted(set(labels)-conflicts)
    pos = {d:i for i,d in enumerate(docs)}
    y = np.array([labels[d] for d in docs])
    x = np.stack([features(d) for d in docs])
    train_pairs = [r for r in rows if all(r[k] in pos for k in SIDES)]
    def margins(pred, pairs, index):
        return np.array([pred[index[r[SIDES[0]]]]-pred[index[r[SIDES[1]]]] for r in pairs])
    def structural():
        return [ExtraTreesClassifier(n_estimators=250,min_samples_leaf=3,random_state=42,n_jobs=3),
                HistGradientBoostingClassifier(max_iter=120,learning_rate=.05,l2_regularization=3,max_leaf_nodes=9,random_state=42)]
    def text_fit(idx):
        vec = TfidfVectorizer(sublinear_tf=True,min_df=4,max_features=50000,ngram_range=(1,2))
        xx = vec.fit_transform(diff(docs[i]) for i in idx)
        return vec, LogisticRegression(C=4,max_iter=400).fit(xx,y[idx])
    pred = np.zeros((len(docs),3))
    for a,b in GroupKFold(5).split(x,groups=[repos[d] for d in docs]):
        for i,m in enumerate(structural()):
            pred[b,i] = m.fit(x[a],y[a]).predict_proba(x[b])[:,1]
        vec,lr = text_fit(a)
        pred[b,2] = lr.predict_proba(vec.transform(diff(docs[i]) for i in b))[:,1]
    choices = []
    for weights in [[1,0,0],[0,1,0],[0,0,1],[.5,.5,0],[.35,.35,.3]]:
        z = pred @ weights
        report = metrics(train_pairs,margins(z,train_pairs,pos))
        auc = roc_auc_score(y,z)
        print(weights,report['accuracy'],report['repo_macro'],auc)
        choices.append((report['accuracy']+report['repo_macro']+auc,weights))
    weights = max(choices)[1]
    print('selected',weights,'unique',len(docs),'conflicts',len(conflicts))
    models = [m.fit(x,y) for m in structural()]
    vec, lr = text_fit(np.arange(len(docs)))
    out = OUT/'joint'
    out.mkdir()
    joblib.dump((models,vec,lr,weights),out/'locked.joblib',compress=3)
    pairs, singles = calibration()
    held = sorted({r[k] for r in pairs for k in SIDES}|{r['context'] for r in singles})
    if {diff(t) for t in held} & {diff(t) for t in docs}:
        raise ValueError('patch overlap')
    xx = np.stack([features(t) for t in held])
    p = np.column_stack([m.predict_proba(xx)[:,1] for m in models]+[lr.predict_proba(vec.transform(diff(t) for t in held))[:,1]]) @ weights
    z = np.log(np.clip(p,1e-6,1-1e-6)/np.clip(1-p,1e-6,1-1e-6))
    lut = dict(zip(held,z.tolist()))
    pm,sm = measure(lambda t:(lut[t],False),pairs,singles)
    for row in (pm,sm):
        del row['order_flip_rate']
    report = dict(pair=pm,single=sm,breakdown=metrics(pairs,margins(z,pairs,{t:i for i,t in enumerate(held)})),cv=choices)
    print(report)
    (out/'calibration.json').write_text(json.dumps(report,allow_nan=False))


if __name__ == '__main__':
    main()
