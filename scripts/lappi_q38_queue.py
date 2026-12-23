"""Bounded one-shot benchmark, launch in the isolated experiments/q38 directory."""
import fcntl
import json
import os
from pathlib import Path
import subprocess
import sys
import time
from datetime import datetime,timezone

HERE=Path(__file__).resolve().parent
ROOT=HERE.parents[1]
sys.path.insert(0,str(ROOT))
from rsi_watch_v34 import gpu,STATE
from lappi_q38_fetch import PINS

JOBS={'8b':25,'bf16':75,'fp8':40,'mixed':65}


def idle():
    busy=gpu('--query-compute-apps=pid')
    free=gpu('--query-gpu=memory.free').splitlines()
    return not busy and len(free)==1 and int(free[0].split()[0])>=74000


def record(status):
    tmp=HERE/'pilot/status.tmp'
    tmp.write_text(json.dumps(dict(time=datetime.now(timezone.utc).isoformat(),jobs=status),indent=2))
    tmp.replace(HERE/'pilot/status.json')
    print(status,flush=True)


def watch():
    if Path.cwd()!=HERE:
        raise ValueError('wrong working directory')
    for name,pin in PINS.items():
        manifest=json.loads((HERE/name/'verified.json').read_text())
        if manifest['revision']!=pin or not all((HERE/name/f['rfilename']).stat().st_size==f['size'] for f in manifest['files']):
            raise ValueError('incomplete checkpoint')
    (HERE/'pilot').mkdir()
    status=dict.fromkeys(JOBS,'waiting')
    deadline=time.monotonic()+24*3600
    for job,minutes in JOBS.items():
        if job=='mixed' and status['fp8']!='completed':
            status[job]='skipped: FP8 not verified'
            break
        status[job]='waiting for idle GPU'
        record(status)
        while time.monotonic()+60*minutes+90 < deadline:
            if idle():
                time.sleep(45)
                if idle():
                    break
            time.sleep(90)
        else:
            status[job]='deadline reached'
            break
        status[job]='running'
        record(status)
        env=dict(os.environ,HF_HUB_OFFLINE='1',HF_HUB_DISABLE_TELEMETRY='1',TOKENIZERS_PARALLELISM='false',OMP_NUM_THREADS='3')
        with (HERE/'pilot'/(job+'.log')).open('x') as f:
            rc=subprocess.run(['timeout','-k','30s',str(minutes)+'m',sys.executable,'-Bu','lappi_q38_pilot.py',job],
                              env=env,stdout=f,stderr=subprocess.STDOUT).returncode
        status[job]='completed' if rc==0 and (HERE/'pilot'/(job+'.json')).exists() else f'failed {rc}'
        record(status)
    record(status)


if __name__=='__main__':
    with (ROOT/STATE/'priority.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        watch()
