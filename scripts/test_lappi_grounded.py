import json
import re
import tempfile
import unittest
from pathlib import Path
from lappi_grounded import dataset, dump, score, train


class Grounded(unittest.TestCase):
    def test_pairs_and_location(self):
        families=set()
        for rows in dataset().values():
            names={r['group'].split(':')[1] for r in rows}
            self.assertFalse(names & families)
            families.update(names)
            _,ok=score(rows,[r['answer'] for r in rows])
            self.assertTrue(all(ok.values()))
            for r in rows:
                target=json.loads(r['answer'])
                self.assertEqual(target['decision']=='regression',target['expected']!=target['actual'])
                hunk=re.search(r'@@ .*?\+(\d+),3 @@\n',r['prompt'])
                line=int(hunk[1])
                for text in r['prompt'][hunk.end():].splitlines():
                    if text.startswith('+    return'):
                        break
                    line+=int(text.startswith((' ','+')))
                else:
                    self.fail('no return')
                self.assertEqual(line,target['line'])

    def test_observable_effects(self):
        for rows in dataset().values():
            groups = {}
            for row in rows:
                answer = json.loads(row['answer'])
                groups.setdefault(row['group'],[]).append(answer)
                self.assertEqual(answer['decision']=='regression',answer['expected']!=answer['actual'])
                self.assertIn('def '+answer['caller']+'(',row['prompt'])
                self.assertIn(answer['test'],row['prompt'])
                self.assertEqual(answer['security_review'],'sensitive_paths=1' in row['prompt'])
            for answers in groups.values():
                self.assertEqual(sorted(a['effect'] for a in answers),['masked','preserved','propagated'])
                masked,preserved,propagated = sorted(answers,key=lambda a:a['effect'])
                self.assertEqual(masked['local_after'],propagated['local_after'])
                self.assertNotEqual(masked['local_before'],masked['local_after'])
                self.assertEqual(preserved['local_before'],preserved['local_after'])
                self.assertEqual(masked['expected'],masked['actual'])
                self.assertNotEqual(propagated['expected'],propagated['actual'])

    def test_teacher(self):
        from lappi_teacher import replay,rows_for,opaque
        rows=rows_for('train')
        self.assertEqual(len(rows),4608)
        self.assertFalse(set(map(opaque,rows)) & {opaque(r) for split in dataset().values() for r in split})
        answers=[r['answer'] for r in rows]
        bad=['invalid']*len(rows)
        self.assertEqual(replay(rows,bad,bad),[])
        self.assertEqual(replay(rows,answers,answers),[])
        self.assertEqual(len(replay(rows,answers,[bad[0]]+answers[1:])),3)
        with self.assertRaises(ValueError):
            replay(dataset()['final'],[],[])

    def test_evidence(self):
        for split in dataset().values():
            combos=set()
            for row in split:
                ref=json.loads(row['answer'])
                self.assertIn('affected_tests_run='+ref['checks'],row['prompt'])
                combos.add((ref['checks'],ref['effect']))
            self.assertEqual(len(combos),9)

    def test_invalid(self):
        rows=dataset()['challenge']
        for bad in ('','{}','{"line":3,"line":4}','x'*2049):
            result,_=score(rows,[bad]*len(rows))
            self.assertEqual(result['schema'],0)
            self.assertEqual(result['misses'],len(rows)//3)
        fake=[dump(dict(json.loads(r['answer']),line=True)) for r in rows]
        self.assertEqual(score(rows,fake)[0]['exact'],0)

    def test_train_only(self):
        data=dataset()
        seen=[]
        class Fake:
            def train(self,adapter,batch,target):
                seen.extend(r['task_id'] for r in batch)
            def generate(self,*args):
                return ['invalid']
        with tempfile.TemporaryDirectory() as tmp:
            train(Fake(),Path('base'),Path(tmp)/'trial',data)
        self.assertGreater(len(seen),len(data['train']))
        self.assertTrue(all(s.startswith('train:') for s in seen))


if __name__=='__main__':
    unittest.main()
