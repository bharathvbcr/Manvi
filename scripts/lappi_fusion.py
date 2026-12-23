"""Pre-specified 80:20 clean-logit fusion, diagnostic only. No test or promotion."""
import json
import time
import joblib
import numpy as np
from lappi_structrank import OUT, SIDES, diff, features, metrics
from lappi_blend import WORK, calibration, measure

CPU = WORK / 'cpu_half'
JOINT = OUT / 'joint'


def structural(texts):
    models, vec, lr, weights = joblib.load(JOINT/'locked.joblib')
    if weights != [.5,.5,0]:
        raise ValueError('unexpected selected model')
    x = np.stack([features(t) for t in texts])
    p = np.mean([m.predict_proba(x)[:,1] for m in models],axis=0)
    return np.log(p.clip(1e-6,1) / (1-p).clip(1e-6,1))


def summarize(z, texts, pairs, singles):
    if not np.isfinite(z).all():
        raise ValueError('invalid predictions')
    lut = dict(zip(texts,z.tolist(),strict=True))
    pm,sm = measure(lambda t:(lut[t],False),pairs,singles)
    for row in (pm,sm):
        del row['order_flip_rate']  # averaged logits cannot recover per-order decisions
    gaps = np.array([lut[r[SIDES[0]]]-lut[r[SIDES[1]]] for r in pairs])
    return dict(pair=pm,single=sm,breakdown=metrics(pairs,gaps))


def main(wait):
    pairs, singles = calibration()
    texts = list(dict.fromkeys([r[k] for r in pairs for k in SIDES]+[r['context'] for r in singles]))
    z = structural(texts)
    joint = summarize(z,texts,pairs,singles)
    prior = json.loads((JOINT/'calibration.json').read_text())
    if any(joint[k]!=prior[k] for k in ('pair','single')):
        raise ValueError('structural parity failed')
    print('Structural parity passed:',len(texts),flush=True)
    if not wait:
        return
    for _ in range(620):
        if (CPU/'review.json').is_file():
            break
        time.sleep(180)
    else:
        raise TimeoutError('incomplete CPU evaluation')
    ref = json.loads((CPU/'review.json').read_text())
    rows = [json.loads(s) for s in (CPU/'scores.jsonl').read_text().splitlines()]
    if [r[0] for r in rows]!=list(range(len(texts))):
        raise ValueError('incomplete scores')
    result = {}
    for i,name in enumerate(('base','half'),1):
        q = np.array([r[i][0] for r in rows])
        plain = summarize(q,texts,pairs,singles)
        for k,expected in zip(('pair','single'),ref[name],strict=True):
            if plain[k]!={a:b for a,b in expected.items() if a!='order_flip_rate'}:
                raise ValueError('reference mismatch')
        result[name] = plain
        result[name+'_fusion'] = summarize(.8*q+.2*z,texts,pairs,singles)
    with (CPU/'fusion_diagnostic.json').open('x') as out:
        json.dump(result,out,indent=2,allow_nan=False)
    print(result)


if __name__=='__main__':
    import sys
    main(sys.argv[1:]==['--wait'])
