"""Coordinate outcome pilots behind the active feature collector. No external APIs."""
import json
import os
import subprocess
import sys
import time
from lappi_tenh_queue import DIR,END,ENV,supervise,HERE,now


def status(record):
    tmp=DIR/'analysis.tmp'
    tmp.write_text(json.dumps(dict(time=now(),jobs=record),indent=2))
    tmp.replace(DIR/'analysis.json')


def main():
    os.umask(0o077)
    (DIR/'analysis.claim').touch(exist_ok=False)
    jobs={k:'waiting' for k in ('8b','fp8')}
    while time.time()<END-120:
        banks=json.loads((DIR/'queue.json').read_text())['jobs']
        for kind in jobs:
            if jobs[kind]!='waiting':
                continue
            state=banks['bank_'+kind]
            if state=='done' and (DIR/kind/'done.json').exists():
                jobs[kind]='running probes'
                status(jobs)
                duration=min(600,int(END-time.time()-45))
                if duration<1:
                    return
                with (DIR/(kind+'_probes.log')).open('x') as log:
                    rc=subprocess.run(['timeout','-k','20s',str(duration)+'s',sys.executable,'-Bu','lappi_tenh_rank.py',kind],
                                      env=dict(ENV,CUDA_VISIBLE_DEVICES=''),stdout=log,stderr=subprocess.STDOUT,cwd=HERE).returncode
                jobs[kind]='complete' if rc==0 else 'error '+str(rc)
            elif state.startswith(('skipped','blocked')) or (state.startswith('failed') and (DIR/f'bank_{kind}_1.log').exists()):
                jobs[kind]='unavailable'
        status(jobs)
        if 'waiting' not in jobs.values():
            break
        time.sleep(30)
    if time.time()>END-180:
        return
    (DIR/'banks.json').write_text(json.dumps(banks))
    supervise([('utility_a',125,['lappi_tenh_utility.py','utility_a','71','0.00002','768'],[]),
               ('utility_b',125,['lappi_tenh_utility.py','utility_b','103','0.00002','768'],['utility_a']),
               ('utility_long',165,['lappi_tenh_utility.py','utility_long','71','0.00002','1536'],['utility_a'])],END)


if __name__=='__main__':
    main()
