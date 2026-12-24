import math
import unittest
from lappi_temperature import fit, crossfit, settled


class TemperatureTests(unittest.TestCase):
    def test_known_temperature(self):
        # 75% positive at constant logit 2*log(3) is calibrated at T=2.
        self.assertAlmostEqual(fit([(2*math.log(3),y) for y in (1,1,1,0)]),2)

    def test_exclusion(self):
        rows = [dict(repo=g,gold_option=y) for g in 'abc' for y in ('clean','likely_defect')]
        logits = [1,2,-3,2,1,-1]
        a,_,n = crossfit(rows,logits)
        rows[0]['gold_option']='likely_defect'
        b,_,_ = crossfit(rows,logits)
        self.assertEqual(n,3)
        self.assertEqual(a[:2],b[:2])
        self.assertTrue(all(x*y>0 for x,y in zip(a,logits)))

    def test_bad_inputs(self):
        for data in [[],[(math.nan,0),(1,1)],[(1,1)]]:
            with self.assertRaises(ValueError):
                fit(data)

    def test_queue(self):
        state = dict(phase='review_required',exit_code=0,gates={'a':'REJECT','b':'REJECT'})
        self.assertFalse(settled(state,'manual_review','NO_WINNER',None))
        self.assertFalse(settled(state,'watch_c',None,None))
        self.assertTrue(settled(state,'manual_review','NO_WINNER','REJECT'))
        self.assertTrue(settled(state,'manual_review','MANUAL_REVIEW',None))
        state['gates']['b']='PROMOTE'
        self.assertTrue(settled(state,'stop_prior_result',None,None))
        self.assertFalse(settled(dict(state,exit_code=1),'stop_prior_result',None,None))


if __name__=='__main__':
    unittest.main()
