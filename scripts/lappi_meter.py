"""Bounded local telemetry. Does not stop the instance or assume a rental price."""
from datetime import datetime, timezone
import json
from pathlib import Path
import re
import subprocess
import time
from rsi_watch_v34 import STATE, sample
from lappi_blend import WORK


def throughput(rows):
    # Only compare increasing, timestamped steps of the same process and epoch.
    windows = {}
    for r in rows:
        match = re.search(r'ep (\d+/\d+) step (\d+)/(\d+)',r['rsi'])
        if match and r['pids'] and r['phase']=='rsi_running':
            epoch,step,n = match.groups()
            points = windows.setdefault((r['pids'],epoch,n),{})
            points.setdefault(int(step),datetime.fromisoformat(r['time'].replace('Z','+00:00')))
    result = []
    for (pid,epoch,n),points in windows.items():
        lo,hi = min(points),max(points)
        seconds = (points[hi]-points[lo]).total_seconds()
        if hi>lo and seconds>0:
            rate = (hi-lo)*3600/seconds
            result.append(dict(pid=pid,epoch=epoch,steps=[lo,hi],total=int(n),steps_per_hour=round(rate,2),
                               remaining_epoch_hours=round((int(n)-hi)/rate,2)))
    return result


def watch():
    dest = STATE/'meter'
    dest.mkdir()
    start = time.monotonic()
    last = start
    active = idle = unknown = 0.
    previous = None
    while time.monotonic()-start < 7*86400:
        now = time.monotonic()
        dt = now-last
        last = now
        if previous is None or dt>240:
            unknown += dt
        elif previous:
            active += dt
            idle = 0.
        else:
            idle += dt
        try:
            live = sample()
            previous = bool(live['pids'])
            rows = [json.loads(line) for line in (STATE/'history.jsonl').read_text().splitlines()]
            rec = dict(time=live['time'],gpu=live['gpu'],pids=live['pids'],gates=live['gates'],
                       throughput=throughput(rows),wall_hours=round((now-start)/3600,3),
                       occupied_hours=round(active/3600,3),unknown_hours=round(unknown/3600,3),
                       idle_minutes=round(idle/60),sweep_complete=(WORK/'sweep/review.json').is_file(),
                       status='BUSY' if previous else 'CHECK_RENTAL' if idle>=900 else 'BETWEEN_JOBS')
        except (OSError, ValueError, KeyError, RuntimeError, TimeoutError, subprocess.SubprocessError) as e:
            idle = 0.
            previous = None
            rec = dict(time=datetime.now(timezone.utc).isoformat(),status='UNKNOWN',error=str(e))
        tmp = dest/'latest.tmp'
        tmp.write_text(json.dumps(rec,indent=2))
        tmp.replace(dest/'latest.json')
        print(json.dumps(rec),flush=True)
        time.sleep(180)


if __name__=='__main__':
    watch()
