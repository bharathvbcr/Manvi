"""Independent, bounded evaluator for the synthetic arithmetic fixture grammar only."""
import ast
from collections import Counter
import json
import operator
import random
import re

from lappi_grounded import build, dump, parse, score

OPS = {ast.Add:operator.add, ast.Sub:operator.sub, ast.Mult:operator.mul,
       ast.FloorDiv:operator.floordiv, ast.Lt:operator.lt, ast.Gt:operator.gt,
       ast.GtE:operator.ge, ast.LtE:operator.le, ast.Eq:operator.eq}


def arithmetic(expression, variable, value):
    if len(expression)>96:
        raise ValueError('expression too long')
    node=ast.parse(expression,mode='eval').body
    def visit(term, depth):
        if depth>4:
            raise ValueError('depth')
        if isinstance(term,ast.Constant) and type(term.value) is int and 0<=term.value<=10000:
            return term.value
        if isinstance(term,ast.Name) and term.id==variable:
            return value
        if isinstance(term,ast.BinOp):
            left,right=term.left,term.right
            op=term.op
        elif isinstance(term,ast.Compare) and len(term.ops)==1:
            left,right=term.left,term.comparators[0]
            op=term.ops[0]
        else:
            raise ValueError('unsupported node')
        if type(op) not in OPS:
            raise ValueError('unsupported operator')
        x=OPS[type(op)](visit(left,depth+1),visit(right,depth+1))
        if abs(x)>1000000:
            raise ValueError('out of bounds')
        return x
    return visit(node,0)


def trace(prompt):
    # Never execute repository or model text. Require the exact fixture shape.
    if len(prompt)>4096:
        raise ValueError('too large')
    def only(pattern):
        matches=re.findall(pattern,prompt,re.M)
        if len(matches)!=1:
            raise ValueError('ambiguous or missing fixture field')
        return matches[0]
    var,n=only(r'^Input: (\w+)=(\d{1,3})$')
    cap,limit,suffix=only(r'^    return (min|max)\(int\(compute\('+re.escape(var)+r'\)\), (-?\d{1,5})\)((?: [*+-] \d)?)$')
    cells=[]
    for prefix in ('-',r'\+'):
        local=arithmetic(only('^'+prefix+r'    return (.+)$'),var,int(n))
        bounded=(min if cap=='min' else max)(int(local),int(limit))
        cells.append((local,arithmetic('x'+suffix,'x',bounded)))
    return cells


def augment(prompt):
    before,after=trace(prompt)
    evidence=dump(dict(before=before,after=after))
    return prompt.removesuffix('JSON:\n')+'Measured [local,caller] for this input: '+evidence+'\nJSON:\n'


def validate(rows):
    for row in rows:
        old,new=trace(row['prompt'])
        ref=parse(row['answer'])
        if dump([old,new])!=dump([[ref['local_before'],ref['expected']],[ref['local_after'],ref['actual']]]):
            raise ValueError('independent execution mismatch')
        if (old[1]!=new[1])!=(ref['decision']=='regression'):
            raise ValueError('verdict mismatch')


def summary(rows,answers):
    metrics,paired=score(rows,answers)
    positives=sum(parse(r['answer'])['decision']=='regression' for r in rows)
    negatives=len(rows)-positives
    tp=positives-metrics['misses']
    tn=metrics['decision']-tp
    metrics.update(recall=tp/positives,specificity=tn/negatives,precision=tp/max(1,tp+metrics['false_alerts']),
                   balanced_accuracy=.5*(tp/positives+tn/negatives),complete_groups=sum(paired.values()))
    return metrics


def cases():
    # Unused task indices. Different instances, same task families: diagnostic, not fresh PRs.
    train=[r for r in build('train',112) if int(r['group'].split(':')[-1])>=64]
    dev=[r for r in build('challenge',28) if int(r['group'].split(':')[-1])>=16]
    for split in (train,dev):
        validate(split)
    return train,dev


def curriculum(rows):
    # Equalize verdict counts; include both code-only and observation-assisted examples.
    batch=[]
    for r in rows:
        ref=json.loads(r['answer'])
        for evidence in (False,True):
            example=dict(r,prompt=augment(r['prompt']) if evidence else r['prompt'])
            batch.extend([example]*(2 if ref['decision']=='regression' else 1))
    random.Random(71).shuffle(batch)
    return batch
