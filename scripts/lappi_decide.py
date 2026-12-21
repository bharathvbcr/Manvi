"""Shadow advice on alternative patches for one task, never an approval. Feed public, complete diffs."""
import hashlib
import io
import json
import sys
import joblib
import numpy as np
from lappi_outcomes import OUT, vector, predict, read, diff, SIDES, metrics

MARGIN = .20
DIGEST = '627ec5137a9cd2f27dad9364f8fb7fcd996116f20c4f6babe1912b67d4d12575'


def load():
    blob = (OUT/'model.joblib').read_bytes()
    if hashlib.sha256(blob).hexdigest()!=DIGEST:
        raise ValueError('unexpected model revision')
    return joblib.load(io.BytesIO(blob))


def usable(text):
    return (isinstance(text,str) and len(text)<=24000 and text.startswith('diff --git ')
            and '\n@@ ' in text and '\x00' not in text and 'GIT binary patch' not in text)


def advice(record, models):
    abstain = dict(decision='escalate',preference=None,shadow=True)
    if not isinstance(record,dict) or record.get('is_private') is not False or record.get('same_task') is not True or record.get('complete') is not True:
        return abstain
    a,b = record.get('left'),record.get('right')
    if not usable(a) or not usable(b):
        return abstain
    x = (vector(a)-vector(b))[None,:]
    z = predict(models,x)[0]
    if not np.isfinite(z) or abs(z)<=MARGIN:
        return abstain
    return dict(decision='escalate',preference='left' if z>0 else 'right',shadow=True,margin=round(float(abs(z)),5))


def holdout():
    path = OUT/'comparison_holdout.json'
    if path.exists():
        raise FileExistsError(path)
    models = load()
    rows = [r for r in read('test') if r['pair_type']=='mswe_pair' and r['better_id'].startswith('mswe:')]
    if not rows or any(r['better_id'].rsplit(':',1)[0]!=r['worse_id'].rsplit(':',1)[0] for r in rows):
        raise ValueError('invalid matched comparisons')
    def repos(rows):
        return {r['repo'].lower() for r in rows}
    if repos(rows) & (repos(read('train'))|repos(read('calibration'))):
        raise ValueError('overlapping repositories')
    x = np.stack([vector(diff(r[SIDES[0]]))-vector(diff(r[SIDES[1]])) for r in rows])
    z = predict(models,x)
    if not np.isfinite(z).all() or not np.allclose(-z,predict(models,-x),rtol=0,atol=1e-12):
        raise ValueError('order parity failed')
    mask = (np.abs(z)>MARGIN) & np.array([all(usable(diff(r[k])) for k in SIDES) for r in rows])
    def result(selected):
        data = [dict(r,group_key=r['better_id'].rsplit(':',1)[0]) for r,v in zip(rows,selected) if v]
        if not data:
            return None
        rep = metrics(data,z[selected])
        rep['tasks'] = len({r['group_key'] for r in data})
        return rep
    report = dict(threshold=MARGIN,model=DIGEST,all=result(np.ones(len(rows),bool)),
                  selective=result(mask),coverage=float(mask.mean()),abstain=int((~mask).sum()))
    with path.open('x') as stream:
        json.dump(report,stream,allow_nan=False,indent=2)
    print(report)


if __name__=='__main__':
    if sys.argv[1:]==['--holdout']:
        holdout()
    else:
        blob = sys.stdin.buffer.read(200001)
        try:
            if len(blob)>200000:
                raise ValueError('oversized request')
            answer = advice(json.loads(blob),load())
        except Exception:
            answer = dict(decision='escalate',preference=None,shadow=True,error=True)
        print(json.dumps(answer))
