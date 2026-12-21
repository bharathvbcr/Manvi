"""One-shot supervisor for Lappi's native v3.4 loop. Run in lappi-pr-data."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import signal
import subprocess
import time

EXP = Path('gpu/exp/qwen3-8b-v3.2')
LOOP = Path('gpu/scripts/run_rsi_loop.sh')
TRAIN = Path('run_v3.3_resume.log')
LOG = Path('run_rsi_v3.4.log')
STATE = Path('rsi_watch')


def tail(path):
    with path.open('rb') as f:
        f.seek(max(0, path.stat().st_size - 4096))
        lines = f.read().decode(errors='replace').splitlines()
        return lines[-1][-300:] if lines else ''


def gpu(query):
    return subprocess.check_output(['nvidia-smi', query, '--format=csv,noheader'],
                                   timeout=10, text=True).strip()


def ready(done, report, busy, processes):
    return done and report and not busy and not processes


def sample():
    train = tail(TRAIN)
    busy = gpu('--query-compute-apps=pid')
    processes = subprocess.run(['pgrep', '-f', r'^(\S*/)?(python[0-9.]*|bash) gpu/scripts/(train_|eval_and_calibrate|run_qwen3_8b_pipeline|run_rsi_loop|rsi_mine_and_gate)'],
                               capture_output=True, text=True, timeout=5)
    if processes.returncode not in (0, 1):
        raise RuntimeError('Process check failed')
    report = EXP / 'eval_report.json'
    done = train.startswith('Done! Reports written to ')
    valid = done and report.is_file() and bool(json.loads(report.read_text())['metrics']['owner_test_all'])
    return dict(time=time.strftime('%FT%TZ', time.gmtime()), training=train, rsi=tail(LOG),
                gpu=gpu('--query-gpu=utilization.gpu,memory.used'), pids=busy,
                ready=ready(done, valid, busy, processes.stdout.strip()),
                gates={p.parent.name: json.loads(p.read_text())['decision']
                       for p in EXP.glob('stage2c_rsi_*/rsi_gate_decision.json')})


def retire_waiter(pid):
    # Only replace a sleeping shell in the native pre-training wait loop.
    proc = Path('/proc') / str(pid)
    fd = os.pidfd_open(pid)
    try:
        args = (proc / 'cmdline').read_bytes().split(b'\0')
        children = (proc / 'task' / str(pid) / 'children').read_text().split()
        if (args != [b'bash', bytes(LOOP), b''] or (proc / 'cwd').resolve() != Path.cwd()
                or len(children) != 1 or (Path('/proc') / children[0] / 'comm').read_text().strip() != 'sleep'
                or 'Still waiting' not in tail(LOG) or (EXP / 'eval_report.json').exists()
                or not gpu('--query-compute-apps=pid')):
            raise RuntimeError('Not an idle RSI waiter; refusing takeover')
        signal.pidfd_send_signal(fd, signal.SIGTERM)
    finally:
        os.close(fd)


def record(status):
    line = json.dumps(status)
    print(line, flush=True)
    with (STATE / 'history.jsonl').open('a') as f:
        print(line, file=f)
    tmp = STATE / 'status.tmp'
    tmp.write_text(line + '\n')
    tmp.replace(STATE / 'status.json')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--replace-waiter', type=int)
    args = parser.parse_args()
    if not args.replace_waiter:
        print(json.dumps(sample()))
        return
    STATE.mkdir(exist_ok=True)
    lock = (STATE / 'lock').open('a')
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    claim = STATE / 'started'
    if claim.exists():
        raise RuntimeError('Already launched; manual review required')
    record(dict(sample(), phase='preflight'))
    subprocess.run(['bash', '-n', str(LOOP)], check=True, timeout=10)
    retire_waiter(args.replace_waiter)
    child = None
    consecutive = 0
    while True:
        try:
            s = sample()
        except (OSError, ValueError, KeyError, subprocess.SubprocessError) as exc:
            consecutive = 0
            record(dict(phase='check_error', error=str(exc)))
            time.sleep(60)
            continue
        if child is None:
            consecutive = consecutive + 1 if s['ready'] else 0
            s['phase'] = 'waiting_for_pipeline'
            if consecutive >= 2:
                if list(EXP.glob('stage2c_rsi_*')) or list(Path('datasets/v3/cloud_safe').glob('pairwise_ranking_rsi_*')):
                    record(dict(s, phase='blocked_existing_outputs'))
                    return
                claim.touch(exist_ok=False)
                with LOG.open('a') as output:
                    child = subprocess.Popen(['bash', str(LOOP)], env=dict(os.environ, WAIT_FOR_PIPELINE='0'),
                                             stdout=output, stderr=subprocess.STDOUT)
                s['phase'] = 'rsi_started'
        elif child.poll() is None:
            s['phase'] = 'rsi_running'
        else:
            record(dict(s, phase='review_required', exit_code=child.returncode))
            return
        record(s)
        time.sleep(60)


if __name__ == '__main__':
    main()
