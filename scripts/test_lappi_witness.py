import json
import unittest
from collections import Counter
from lappi_grounded import dataset,parse
from lappi_witness import arithmetic, cases, curriculum, summary, validate, trace


class Checks(unittest.TestCase):
    def test_reference(self):
        prior=dataset()
        for rows in prior.values():
            validate(rows)
        train,dev=cases()
        self.assertFalse({r['prompt'] for r in train+dev} & {r['prompt'] for rows in prior.values() for r in rows})
        batch=curriculum(train)
        self.assertEqual(Counter(parse(r['answer'])['decision'] for r in batch),{'regression':768,'unchanged':768})
        for r in dev:
            with self.assertRaises(ValueError):
                trace(r['prompt']+'+    return 1\n')
        correct=summary(dev,[r['answer'] for r in dev])
        self.assertEqual(correct['balanced_accuracy'],1.)
        wrong=summary(dev,['{}']*len(dev))
        self.assertEqual(wrong['balanced_accuracy'],0.)
        always=summary(dev,[json.dumps(dict(parse(r['answer']),decision='unchanged')) for r in dev])
        self.assertEqual(always['balanced_accuracy'],.5)
        self.assertEqual(always['recall'],0.)

    def test_bounded(self):
        for expr in ['foo(1)','x.__class__','x**20','[1]','999999999','1'*100]:
            with self.assertRaises(ValueError):
                arithmetic(expr,'x',1)
        with self.assertRaises(ValueError):
            trace('incomplete')


if __name__=='__main__':
    unittest.main()
