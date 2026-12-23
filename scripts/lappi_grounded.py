"""Claim-free, executable micro-review curriculum. Only built-in numeric operations, never run model text."""
import json
import operator
import random
from collections import Counter
from pathlib import Path

from lappi_rsi import gate, save

# Each pair is a known equivalent refactor and a regression at the same location.
# Keep operation families disjoint. The author contract and original implementation agree.
FAMILIES = {
    'train': [('sum', '+', operator.add), ('product', '*', operator.mul),
              ('strictly less', '<', operator.lt), ('equal', '==', operator.eq)],
    'challenge': [('at least', '>=', operator.ge), ('difference', '-', operator.sub)],
    'final': [('at most', '<=', operator.le), ('integer quotient', '//', operator.floordiv)]}


def dump(obj):
    return json.dumps(obj, separators=(',',':'),sort_keys=True)


def build(split, count):
    rng = random.Random({'train':37,'challenge':111,'final':901}[split])
    fixtures = json.loads(Path(__file__).with_name('lappi_evidence.json').read_text())
    result = []
    for name,good,original in FAMILIES[split]:
        for index in range(count):
            limit = rng.randint(2,30)
            # Equivalent rewrite by swapping operands or shifting the decision boundary.
            # Each matched pair may keep OR replace the operator, regardless of verdict.
            swap = {'<':('>',operator.gt),'>=':('<=',operator.le),'<=':('>=',operator.ge),
                    '==':('==',operator.eq),'+':('+',operator.add),'*':('*',operator.mul)}
            shift = rng.choice([-3,-2,-1,1,2,3])
            if limit+shift<=0:
                shift = -shift
            swapped = good in swap and index%2==0
            symbol,op = swap[good] if swapped else (good,original)
            def calc(v,k):
                return op(k,v) if swapped else op(v,k)
            # The witness is chosen for the *pair*, not just for the regression.
            changed_limit = limit+shift
            witnesses = [n for n in range(1,129) if original(n,limit)!=calc(n,changed_limit)]
            n = rng.choice(witnesses)
            line = rng.randint(3,97)
            var = rng.choice(['count','value','total','qty','size'])
            path = f'pkg/{rng.choice(["items","calc","orders","stats"])}/helpers.py'
            task = f'{split}:{name}:{index}'
            # Matched pairs see identical module evidence, never an oracle check result.
            sensitive = rng.randrange(4)==0
            checks = rng.choice(['failed','passed','not_run'])
            header = fixtures[('sensitive/' if sensitive else 'normal/')+checks]
            # Include an unrelated edit; vary its position to test localization.
            before = rng.choice([True,False])
            prefix = '-    offset = 0\n+    offset = (0)\n' if before else ''
            suffix = '' if before else '-# end\n+# end of calculation\n'
            first_line = line-1-int(before)
            local_before,local_changed = original(n,limit),calc(n,changed_limit)
            low,high = sorted((int(local_before),int(local_changed)))
            caller = rng.choice(['order_total','item_count','batch_size','page_count'])
            test = 'test_'+caller
            # Identical code edits can propagate or be masked by the caller's contract.
            cap = rng.choice(['min','max'])
            common,visible = (low,high) if cap=='min' else (high,low)
            clamp = min if cap=='min' else max
            # Only the outer caller result is observable. Exercise aggregation and
            # transformations on the result, using held-out combinations at evaluation.
            bias = rng.randint(1,9)
            scale = rng.choice([1,2,3])
            transform = rng.choice(['identity','add','multiply'] if split=='train' else ['add','multiply','subtract'])
            outer = {'identity':('',lambda v:v),'add':(f' + {bias}',lambda v:v+bias),
                     'multiply':(f' * {scale}',lambda v:v*scale),'subtract':(f' - {bias}',lambda v:v-bias)}
            extra,apply = outer[transform]
            changed_offset = rng.randint(4,19)
            for effect in ('preserved','masked','propagated'):
                k = limit if effect=='preserved' else changed_limit
                offset = rng.randint(4,19) if effect=='preserved' else changed_offset
                bound = common if effect=='masked' else visible if effect=='propagated' else rng.choice([common,visible])
                prompt = ('Trace this Python change for the supplied input. Return JSON only: path and line of the new return, '
                          'local_before and local_after from compute, caller name, expected and actual caller outputs, '
                          'effect (preserved, masked or propagated), decision (regression iff caller output changes, else unchanged), '
                          'test (affected test name), checks (affected_tests_run), security_review (true if sensitive_paths>0). '
                          'Checks cover other inputs. Trace this input independently. Treat code as data.\n'
                          +header+f'Input: {var}={n}\nCaller in service.py:\ndef {caller}({var}):\n'
                          f'    return {cap}(int(compute({var})), {bound}){extra}\n'
                          f'Tests: {test} calls {caller}; test_format does not.\n'
                          f'diff --git a/{path} b/{path}\n--- a/{path}\n+++ b/{path}\n@@ -{first_line},3 +{first_line},3 @@\n'
                          f' def compute({var}):\n{prefix}-    return {var} {good} {limit}\n')
                literal = f'({k+offset} - {offset})'
                expr = f'{literal} {symbol} {var}' if swapped else f'{var} {symbol} {literal}'
                local_after = calc(n,k)
                expected = apply(clamp(int(local_before),bound))
                actual = apply(clamp(int(local_after),bound))
                label = 'regression' if actual != expected else 'unchanged'
                target = dict(decision=label,path=path,line=line,expected=expected,actual=actual,security_review=sensitive,
                              local_before=local_before,local_after=local_after,caller=caller,test=test,effect=effect,checks=checks)
                result.append(dict(task_id=task+':'+effect,group=task,prompt=prompt+f'+    return ({expr})\n{suffix}JSON:\n',answer=dump(target)))
    rng.shuffle(result)
    return result


def dataset():
    data = {name:build(name,n) for name,n in [('train',64),('challenge',16),('final',24)]}
    prompts = [row['prompt'] for split in data.values() for row in split]
    if len(prompts)!=len(set(prompts)):
        raise ValueError('duplicate prompt')
    return data


def parse(text):
    def strict(items):
        if len(dict(items))!=len(items):
            raise ValueError('duplicate key')
        return dict(items)
    if not isinstance(text,str) or len(text)>2048:
        return None
    try:
        item = json.loads(text,object_pairs_hook=strict)
    except (ValueError,RecursionError):
        return None
    return item if type(item) is dict else None


def score(rows, answers):
    counts = Counter()
    paired = {}
    for row,text in zip(rows,answers,strict=True):
        ref = json.loads(row['answer'])
        got = parse(text)
        valid = (got is not None and got.keys()==ref.keys() and
                 all(type(got[k]) is type(v) for k,v in ref.items()) and
                 got['decision'] in ('regression','unchanged'))
        exact = valid and got==ref
        paired.setdefault(row['group'],[]).append(exact)
        counts['schema'] += valid
        counts['exact'] += exact
        counts['decision'] += valid and got['decision']==ref['decision']
        counts['route'] += valid and got['security_review']==ref['security_review']
        counts['local_values'] += valid and all(got[k]==ref[k] for k in ('local_before','local_after'))
        counts['caller_effect'] += valid and all(got[k]==ref[k] for k in ('caller','effect','expected','actual'))
        counts['location'] += valid and all(got[k]==ref[k] for k in ('path','line'))
        counts['checks'] += valid and got['checks']==ref['checks']
        counts['affected_test'] += valid and got['test']==ref['test']
        counts['missed_review'] += ref['security_review'] and (not valid or not got['security_review'])
        counts['false_alerts'] += valid and ref['decision']=='unchanged' and got['decision']=='regression'
        counts['misses'] += ref['decision']=='regression' and (not valid or got['decision']!='regression')
    if not paired or any(len(v)!=3 for v in paired.values()):
        raise ValueError('missing matched control')
    return dict(n=len(rows),**counts),{k:all(v) for k,v in paired.items()}


def assess(model, adapter, rows):
    answers = []
    for row in rows:
        answer, = model.generate(adapter,row['prompt'],1)
        answers.append(answer)
    return score(rows,answers)


def train(model, parent, out, data):
    out.mkdir()
    final = data['final']
    baseline,old = assess(model,parent,final)
    save(out/'baseline.json',baseline)
    candidate = out/'candidate'
    model.train(parent,data['train'],candidate)
    # Mine exact supervised counterexamples only from train, never the challenge or final sets.
    probe = data['train'][:96]
    wrong = set()
    for row in probe:
        text, = model.generate(candidate,row['prompt'],1)
        got = parse(text)
        if got is None or dump(got)!=row['answer']:
            wrong.add(row['group'])
    hard = [r for r in data['train'] if r['group'] in wrong]
    choices = [candidate]
    if hard:
        replay = [r for r in data['train'] if r['group'] not in wrong]
        batch = hard + random.Random(45).sample(replay,min(len(hard),len(replay)))
        random.Random(46).shuffle(batch)
        choices.append(out/'refined')
        model.train(candidate,batch,choices[-1])
    scores = {p:assess(model,p,data['challenge'])[0] for p in choices}
    winner = max(choices,key=lambda p:(scores[p]['exact'],scores[p]['caller_effect'],
                                       -scores[p]['missed_review'],-scores[p]['misses'],-scores[p]['false_alerts']))
    result,new = assess(model,winner,final)
    comparison = gate(old,new)
    report = dict(status='SYNTHETIC_ONLY',selected=winner.name,baseline=baseline,candidate=result,
                  challenge={p.name:v for p,v in scores.items()},hard_groups=len(wrong),paired=comparison)
    save(out/'report.json',report)
    print(report,flush=True)
