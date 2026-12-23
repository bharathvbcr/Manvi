"""Run isolated paired trial after the original FP8 + mixed pilot, reusing its lock and thermal budget."""
import fcntl
import json
import os
import subprocess
import sys
import time
from pathlib import Path
from lappi_q38_queue import HERE, ROOT, STATE, idle


def run():
    if Path.cwd()!=HERE:
        raise ValueError('wrong working directory')
    pilot=HERE/'pilot'
    status=pilot/'status.json'
    if (pilot/'paired').exists():
        raise FileExistsError('already ran')
    print('Waiting for original mixed pilot',flush=True)
    for _ in range(240):
        jobs=json.loads(status.read_text())['jobs']
        if jobs['mixed']=='completed':
            break
        if jobs['mixed'].startswith(('skipped','failed','deadline')):
            raise SystemExit('No valid mixed pilot')
        time.sleep(30)
    else:
        raise TimeoutError('2h wait expired')
    baseline=json.loads((pilot/'mixed.json').read_text())
    if baseline['params']!=4718592 or not (pilot/'dual.safetensors').is_file():
        raise RuntimeError('missing control')
    with (ROOT/STATE/'priority.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        if not idle():
            raise RuntimeError('GPU busy')
        time.sleep(30)
        if not idle():
            raise RuntimeError('GPU busy')
        print('Starting paired-order control comparison',flush=True)
        subprocess.run(['timeout','-k','30s','35m',sys.executable,'-Bu','lappi_paired.py'],check=True,
                       env=dict(os.environ,HF_HUB_OFFLINE='1',OMP_NUM_THREADS='3',TOKENIZERS_PARALLELISM='false'))
        print('Done: pilot/paired/report.json',flush=True)


if __name__=='__main__':
    run()
