"""Blind synthetic teacher exchange. Only oracle-confirmed training disagreements enter replay."""
import argparse
import hashlib
import json
from pathlib import Path
from lappi_grounded import build,dataset,dump,parse,score
from lappi_rsi import save


def opaque(row):
    return hashlib.sha256(row['prompt'].encode()).hexdigest()


def rows_for(split):
    data=dataset()
    if split=='train':
        # Reserve the pilot examples; only send new synthetic tasks for teaching.
        used={r['group'] for r in data['train']}
        return [r for r in build('train',448) if r['group'] not in used]
    return data[split]


def load_answers(path,rows):
    expected={opaque(row) for row in rows}
    values={}
    with path.open() as stream:
        for line in stream:
            if len(line)>8192:
                raise ValueError('oversize response')
            obj=json.loads(line)
            if obj['id'] not in expected or obj['id'] in values or not isinstance(obj['answer'],str):
                raise ValueError('unexpected response')
            values[obj['id']]=obj['answer']
    if values.keys()!=expected:
        raise ValueError('incomplete response set')
    return [values[opaque(r)] for r in rows]


def replay(rows,teacher,student):
    hard=set()
    if any(not r['group'].startswith('train:') for r in rows):
        raise ValueError('evaluation replay prohibited')
    for r,t,s in zip(rows,teacher,student,strict=True):
        if dump(parse(t))==r['answer'] and dump(parse(s))!=r['answer']:
            hard.add(r['group'])
    # Keep all controls; never train on raw external text or trust a teacher as truth.
    return [r for r in rows if r['group'] in hard]


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('split',choices=['train','challenge','final'])
    parser.add_argument('output',type=Path)
    parser.add_argument('--answers',type=Path)
    parser.add_argument('--student',type=Path)
    args=parser.parse_args()
    rows=rows_for(args.split)
    if len(set(map(opaque,rows)))!=len(rows):
        raise ValueError('duplicate prompt')
    if args.student and (args.split!='train' or not args.answers):
        parser.error('student replay needs train and teacher responses')
    if not args.answers:
        with args.output.open('x') as stream:
            for r in rows:
                print(dump(dict(id=opaque(r),prompt=r['prompt'])),file=stream)
        print('blind synthetic prompts:',len(rows))
        return
    answers=load_answers(args.answers,rows)
    if args.student:
        batch=replay(rows,answers,load_answers(args.student,rows))
        with args.output.open('x') as stream:
            for row in batch:
                print(dump(row),file=stream)
        print('verified replay rows:',len(batch))
    else:
        result,paired=score(rows,answers)
        save(args.output,dict(metrics=result,exact_groups=sum(paired.values()),groups=len(paired)))


if __name__=='__main__':
    main()
