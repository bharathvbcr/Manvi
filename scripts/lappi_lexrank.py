"""Independent CPU pairwise control. Train from text alone, not PR labels or metadata at inference."""
import json
import numpy as np
from sklearn.feature_extraction.text import TfidfVectorizer
from sklearn.linear_model import LogisticRegression
from lappi_blend import WORK, ROOT, calibration, groups, measure
from train_dpo_hard_errors import load_jsonl


def main():
    pairs, singles = calibration()
    path = ROOT / 'pairwise_ranking/train.jsonl'
    if groups([path]) & groups([ROOT / 'pairwise_ranking/calibration.jsonl', ROOT / 'calibration.jsonl']):
        raise ValueError('group overlap')
    train = load_jsonl(path)
    def sides(rows):
        return [r[k].strip() for k in ('better_context', 'worse_context') for r in rows]
    docs = sides(train)
    held = set(sides(pairs) + [r['context'].strip() for r in singles])
    if held.intersection(docs):
        raise ValueError('duplicate calibration contexts')
    vec = TfidfVectorizer(sublinear_tf=True, min_df=3, max_features=60000, ngram_range=(1, 2))
    vec.fit(sorted(set(docs)))
    n = len(train)
    x = vec.transform(docs)
    # Randomize orientation and balance total loss across repository groups.
    sign = np.random.default_rng(42).choice([-1, 1], n)
    _, idx, count = np.unique([r['group_key'] for r in train], return_inverse=True, return_counts=True)
    weights = 1 / np.sqrt(count[idx])
    clf = LogisticRegression(C=4, fit_intercept=False, max_iter=300)
    clf.fit((x[:n] - x[n:]).multiply(sign[:, None]), sign, sample_weight=weights / weights.mean())
    keys = sorted(held)
    scores = dict(zip(keys, clf.decision_function(vec.transform(keys)).tolist()))
    pm, sm = measure(lambda text: (scores[text.strip()], False), pairs, singles)
    # There are no A/B prompts; do not report an artificial zero flip rate.
    report = dict(train=n, unique_train=len(set(docs)), groups=len(count), calibration_pairs=len(pairs),
                  pairwise_acc=pm['pairwise_acc'], roc_auc=sm['roc_auc'], pr_auc=sm['pr_auc'])
    print(report)
    with (WORK / 'lexrank.json').open('x') as out:
        json.dump(report, out, allow_nan=False)


if __name__ == '__main__':
    main()
