"""Audit public Foundry AI SWE-PRBench eval_100, CC BY 4.0. Output IDs, not code or comments."""
import gzip
import hashlib
import json
from pathlib import Path
import sys
from urllib.request import urlopen

URL='https://huggingface.co/datasets/foundry-ai/swe-prbench/resolve/b87f5797aef3ed2c3153bb1304ea4d801d36ba6e/dataset/evals/eval_100.json'
SHA='0f08bc5719763749ead7b71270ed79ab4955aad3e5c94b25827a5ebb7256ac25'


def canon(repo):
    return repo.strip().lower().removeprefix('https://github.com/').strip('/').removesuffix('.git')


def audit(root):
    sys.path.insert(0,str(Path('tools/pipeline/v3').resolve()))
    from schema import diff_sha256
    with urlopen(URL,timeout=20) as stream:
        raw=stream.read(2884949)
    if hashlib.sha256(raw).hexdigest()!=SHA:
        raise ValueError('benchmark changed')
    rows=json.loads(raw)
    if len(rows)!=100 or len({r['task_id'] for r in rows})!=100:
        raise ValueError('invalid manifest')
    repos,ids,patches=set(),set(),set()
    shards=sorted(root.glob('stage1_cpt/*.gz'))+sorted(root.glob('stage2_sft/*/*.gz'))
    if len(shards)<39:
        raise ValueError('incomplete training manifest')
    files=shards+[root/'train.jsonl',root/'calibration.jsonl',*root.glob('*/train.jsonl'),
                  *root.glob('*/calibration.jsonl'),*root.glob('*/sft_rsi_train.jsonl'),
                  *root.glob('test*.jsonl'),*root.glob('*/test.jsonl')]
    n=0
    for path in files:
        with (gzip.open(path) if path.suffix=='.gz' else path.open('rb')) as stream:
            for line in stream:
                row=json.loads(line)
                if row.get('is_private') or not row.get('repo'):
                    raise ValueError('invalid training source')
                repos.add(canon(row['repo']))
                n+=1
                if row.get('source')=='swe_prbench':
                    ids.add(row['id'].removeprefix('swe_prbench:'))
                for k in ('context','better_context','worse_context','text'):
                    if k in row:
                        patch=row[k].partition('diff --git ')[2].split('\n<|verdict|>')[0].strip()
                        if patch:
                            patches.add(diff_sha256('diff --git '+patch))
    held=[]
    for r in rows:
        patch=r['diff_patch'].strip()
        repo=canon(r['repo_url'])
        if (not patch.startswith('diff --git ') or not repo or repo in repos or canon(r['repo']) in repos
                or r['task_id'] in ids or diff_sha256(patch) in patches):
            continue
        held.append(dict(task_id=r['task_id'],repo=repo))
    return dict(source=URL,creator='Foundry AI',license='CC-BY-4.0',sha256=SHA,records_scanned=n,
                benchmark_size=len(rows),known_task_ids=sum(r['task_id'] in ids for r in rows),
                eligible_count=len(held),eligible_repos=len({r['repo'] for r in held}),
                scope='repository and exact normalized patch screen, not base pretraining or fork clearance',eligible=held)


if __name__=='__main__':
    from lappi_priority import RUN,ROOT
    from lappi_rsi import save
    result=audit(ROOT)
    save(RUN/'benchmark_audit.json',result)
    print({k:v for k,v in result.items() if k!='eligible'})
