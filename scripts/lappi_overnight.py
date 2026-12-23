"""Read-only companion to the Lappi supervisor. Writes only overnight reports."""
import json
import shutil
import time
from datetime import datetime, timezone
from pathlib import Path

STATUS = Path('rsi_watch/status.json')
OUT = STATUS.parent / 'overnight'
EXP = Path('gpu/exp/qwen3-8b-v3.2')


def classify(s, age, quiet, free):
    if s['phase'] == 'review_required':
        return 'finished' if s['exit_code'] == 0 else 'failed'
    if s['phase'].startswith('blocked'):
        return 'blocked'
    if age > 180 or s['phase'] == 'check_error':
        return 'watcher_unhealthy'
    if free < 10:
        return 'low_disk'
    if quiet > 1800:
        return 'check_progress'
    return 'monitoring'


def snapshot():
    now = time.time()
    s = json.loads(STATUS.read_text())
    age = int(now - STATUS.stat().st_mtime)
    log = Path('run_rsi_v3.4.log' if s['phase'].startswith('rsi') else 'run_v3.3_resume.log')
    quiet = int(now - log.stat().st_mtime)
    free = shutil.disk_usage('.').free // 2**30
    state = classify(s, age, quiet, free)
    record = dict(state=state, heartbeat_age_s=age, log_age_s=quiet, free_gib=free, supervisor=s)
    if state in ('finished', 'failed', 'blocked'):
        for key, name in [('ranking', 'rsi_vs_stage2a_comparison.json'),
                          ('hunk', 'stage2b_hunk_decision/v35_review/report.json')]:
            path = EXP / name
            record[key] = json.loads(path.read_text()) if path.is_file() else None
        if state == 'finished' and (not record['hunk'] or not s.get('gates') or
                ('PROMOTE' in s['gates'].values() and not record['ranking'])):
            record['state'] = 'missing_results'
    return record


def main():
    OUT.mkdir(exist_ok=False)
    for _ in range(144):
        try:
            row = snapshot()
        except (OSError, ValueError, KeyError, TypeError) as exc:
            row = dict(state='read_error', error=str(exc))
        row['checked_at'] = datetime.now(timezone.utc).isoformat()
        line = json.dumps(row)
        with (OUT / 'history.jsonl').open('a') as stream:
            print(line, file=stream)
        tmp = OUT / 'latest.tmp'
        tmp.write_text(json.dumps(row, indent=2) + '\n')
        tmp.replace(OUT / 'latest.json')
        print(row['checked_at'], row['state'], flush=True)
        if row['state'] in ('finished', 'failed', 'blocked', 'missing_results'):
            return
        time.sleep(300)


if __name__ == '__main__':
    main()
