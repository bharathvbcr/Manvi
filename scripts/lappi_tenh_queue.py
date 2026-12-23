"""One-shot experiment manager. No child may outlive the fixed UTC window."""
import datetime as dt
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time
from lappi_tenh_data import DIR,ROOT
from lappi_q38_queue import STATE,idle

END=dt.datetime.fromisoformat('2026-12-23T14:16:00+00:00').timestamp()
HERE=DIR.parent
ENV=dict(os.environ,HF_HUB_OFFLINE='1',HF_HUB_DISABLE_TELEMETRY='1',TOKENIZERS_PARALLELISM='false',OMP_NUM_THREADS='3',OPENBLAS_NUM_THREADS='1')


def now():
    return dt.datetime.now(dt.timezone.utc).isoformat()


def supervise(stages,until):
    tasks={name:'queued' for name,_,_,_ in stages}
    stop=time.monotonic()+min(36000,until-time.time())
    def left():
        return min(until-time.time(),stop-time.monotonic())
    def update(name,state):
        tasks[name]=state
        record=dict(time=now(),end=until,jobs=tasks)
        temp=DIR/'queue.tmp'
        temp.write_text(json.dumps(record,indent=2))
        temp.replace(DIR/'queue.json')
        print(record,flush=True)
    for name,minutes,args,needs in stages:
        if any(tasks[n]!='done' for n in needs):
            update(name,'blocked: missing prerequisite')
            continue
        with (ROOT/STATE/'priority.lock').open('a') as lock:
            update(name,'waiting for lock and idle GPU')
            while left()>150:
                try:
                    fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
                    if idle():
                        time.sleep(15)
                        if idle():
                            break
                    fcntl.flock(lock,fcntl.LOCK_UN)
                except BlockingIOError:
                    pass
                time.sleep(30)
            else:
                update(name,'skipped: deadline')
                continue
            if shutil.disk_usage(DIR).free<50*2**30:
                update(name,'skipped: low disk')
                continue
            for attempt in range(2 if name.startswith('bank') else 1):
                budget=int(min(minutes*60,left()-45))
                if budget<60 or not idle():
                    update(name,'skipped: deadline or busy')
                    break
                cmd=['timeout','-k','25s',str(budget)+'s',sys.executable,'-Bu',*args]
                update(name,'running '+str(attempt+1))
                with (DIR/f'{name}_{attempt}.log').open('x') as stream:
                    child=subprocess.Popen(cmd,env=ENV,cwd=HERE,stdout=stream,stderr=subprocess.STDOUT,start_new_session=True)
                    try:
                        while child.poll() is None:
                            try:
                                child.wait(timeout=30)
                            except subprocess.TimeoutExpired:
                                update(name,'running '+str(attempt+1))
                                if left()<35:
                                    raise TimeoutError('deadline')
                    finally:
                        if child.poll() is None:
                            os.killpg(child.pid,signal.SIGTERM)
                            try:
                                child.wait(timeout=15)
                            except subprocess.TimeoutExpired:
                                os.killpg(child.pid,signal.SIGKILL)
                                child.wait()
                update(name,'done' if not child.returncode else f'failed {child.returncode}')
                if not child.returncode or child.returncode==124:
                    break


if __name__=='__main__':
    os.umask(0o077)
    if not 0<END-time.time()<=36000:
        raise SystemExit('outside authorized window')
    phase,=sys.argv[1:]
    if phase=='banks':
        (DIR/'bank.claim').touch(exist_ok=False)
        supervise([(f'bank_{k}',m,['lappi_tenh_bank.py',k],[]) for k,m in [('8b',60),('fp8',150)]],END)
    else:
        raise SystemExit('unknown phase')
