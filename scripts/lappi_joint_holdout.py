"""Single external evaluation of the locked CPU model, with native Platt scaling."""
import json
from sklearn.metrics import log_loss, average_precision_score, roc_auc_score
from lappi_fusion import JOINT, structural
from lappi_structrank import DATA, ROOT, SIDES, diff, groups, load_jsonl
from lappi_blend import EXP
from eval_and_calibrate import fit_platt_and_conformal


def main():
    baseline = json.loads((EXP/'eval_report.json').read_text())['metrics']
    files = [d/(s+'.jsonl') for d in [ROOT,DATA] for s in ['train','calibration']]
    known = groups(files)
    docs = {diff(r[k]) for p in files for r in load_jsonl(p) for k in (SIDES if p.parent==DATA else ('context',))}
    cal = load_jsonl(ROOT/'calibration.jsonl')
    platt, _ = fit_platt_and_conformal([dict(logodds=-z,y=int(r['gold_option']=='likely_defect'))
        for r,z in zip(cal,structural([r['context'] for r in cal]),strict=True)])
    result = {}
    for s,name in [('owner','owner_test_all'),('r1','r1_test'),('mswe_pairs','mswe_pairs_test')]:
        path = ROOT/('test_'+s+'.jsonl')
        rows = load_jsonl(path)
        if groups([path]) & known or any(diff(r['context']) in docs for r in rows):
            raise ValueError('overlap')
        y = [int(r['gold_option']=='likely_defect') for r in rows]
        ref = baseline[name]
        if len(y)!=ref['n'] or sum(y)!=ref['n_pos']:
            raise ValueError('baseline mismatch')
        p = platt.predict_proba(-structural([r['context'] for r in rows])[:,None])[:,1].clip(1e-6,1-1e-6)
        scores = dict(roc_auc=roc_auc_score(y,p),pr_auc=average_precision_score(y,p),log_loss_platt=log_loss(y,p))
        result[s]=dict(n=len(y),groups=len(groups([path])),sft={k:ref[k] for k in scores},joint=scores)
    with (JOINT/'holdout.json').open('x') as f:
        json.dump(result,f,indent=2,allow_nan=False)
    print(result)


if __name__ == '__main__':
    main()
