"""Build restricted local-only matched-patch data from the approved cloud-safe bundle."""
from collections import Counter,defaultdict
import hashlib
import json
import os
from pathlib import Path
import random
import sys

ROOT=Path(__file__).resolve().parents[2]
DIR=Path(__file__).resolve().parent/'tenh'


def assemble(source,owner,cal,blocked,held,normalize):
    tasks=defaultdict(list)
    for repo,task,a,b in source:
        tasks[('attempt',repo.lower(),task)].append((a,b))
    for repo,task,a,b in owner:
        if repo.lower() not in blocked:
            tasks[('owner',repo.lower(),task)].append((a,b))
    # Stable repository partition stratified by domain. Never train on development repos.
    dev=set()
    for domain in ('attempt','owner'):
        repos=Counter(repo for kind,repo,_ in tasks if kind==domain)
        if len(repos)<3:
            raise ValueError('insufficient repositories')
        dev.add(repos.most_common()[2][0])
    entries=[]
    for (kind,repo,task),pairs in sorted(tasks.items()):
        if repo in blocked:
            raise ValueError('blocked train repository')
        for a,b in pairs:
            entries.append(('dev' if repo in dev else 'train',kind,repo,task,a,b))
    entries.extend(('audit',kind,repo.lower(),task,a,b) for kind,repo,task,a,b in cal)
    docs={}
    rows=[]
    prior={}
    for split,kind,repo,task,a,b in entries:
        keys=[normalize(p) for p in (a,b)]
        if keys[0]==keys[1] or any(not p.startswith('diff --git ') or '<|' in p or '\x00' in p for p in (a,b)):
            continue
        if split!='audit' and any(k in held for k in keys):
            continue
        for k,p in zip(keys,(a,b)):
            if prior.setdefault(k,split)!=split:
                raise ValueError('normalized patch crossed splits')
            docs.setdefault(k,p)
        rows.append(dict(split=split,kind=kind,repo=repo,task=task,keys=keys))
    for split in ('train','dev','audit'):
        if not all(any(r['kind']==k and r['split']==split for r in rows) for k in ('owner','attempt')):
            raise ValueError('empty domain '+split)
    return docs,rows


def main():
    os.umask(0o077)
    os.chdir(ROOT)
    sys.path.insert(0,str(ROOT))
    from lappi_outcomes import candidates,read,diff,diff_sha256,SIDES,is_permissive_license,load_jsonl,ROOT as DATA
    from lappi_consistency import groups
    owner,cal=[],[]
    blocked,held=set(),set()
    for split in ('calibration','test','train'):
        for r in read(split):
            a,b=(diff(r[k]) for k in SIDES)
            if split!='train':
                blocked.add(r['repo'].lower())
                held.update(diff_sha256(p) for p in (a,b))
            if r['pair_type']=='owner_postfix' and r['licence']=='owner-granted':
                entry=(r['repo'],r['group_key'],a,b)
                if split=='train':
                    owner.append(entry)
                elif split=='calibration':
                    cal.append(('owner',*entry))
            if split=='calibration' and r['pair_type']=='mswe_pair' and r['better_id'].startswith('mswe:'):
                task=r['better_id'].rsplit(':',1)[0]
                if task!=r['worse_id'].rsplit(':',1)[0] or not is_permissive_license(r['licence']):
                    raise ValueError('invalid task match')
                cal.append(('attempt',r['repo'],task,a,b))
    for path in [DATA/'calibration.jsonl',*DATA.glob('test_*.jsonl')]:
        groups([path])
        for r in load_jsonl(path):
            held.add(diff_sha256(diff(r['context'])))
    docs,rows=assemble(candidates(),owner,cal,blocked,held,diff_sha256)
    counts={}
    for split in ('train','dev','audit'):
        for kind in ('attempt','owner'):
            selected=[r for r in rows if (r['split'],r['kind'])==(split,kind)]
            counts[split+'_'+kind]=dict(pairs=len(selected),tasks=len({r['task'] for r in selected}),repos=len({r['repo'] for r in selected}))
    print(counts,len(docs))
    DIR.mkdir()
    file=DIR/'data.json'
    file.write_text(json.dumps(dict(docs=docs,rows=rows)))
    (DIR/'manifest.json').write_text(json.dumps(dict(sha=hashlib.sha256(file.read_bytes()).hexdigest(),counts=counts,unique=len(docs))))


if __name__=='__main__':
    main()
