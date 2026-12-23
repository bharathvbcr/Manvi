"""Read-only overnight summary for the active Lappi queue. Run in lappi-pr-data."""
import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import re
import time
from zoneinfo import ZoneInfo
from lappi_overnight import EXP, STATUS
from rsi_watch_v34 import tail

ZONE = ZoneInfo('America/Chicago')
METER = STATUS.parent/'meter/latest.json'


def read(path):
    return json.loads(path.read_text())


def summary(initial, now):
    lines = ['# Lappi-PR | '+now.astimezone(ZONE).strftime('%Y-%m-%d %H:%M %Z')]
    meter = read(METER)
    age = now.timestamp()-METER.stat().st_mtime
    if age>420 or meter['status']=='UNKNOWN':
        lines.append('WARNING: GPU telemetry stale or unavailable; verify rental and training directly.')
    else:
        lines.append(f"GPU: {meter['status']}, {meter['gpu']}; consecutive idle minutes: {meter['idle_minutes']}")
        if initial and meter['wall_hours']>=initial['wall_hours']:
            lines.append('Since monitor started (sampled hours): '+', '.join(
                f'{key}={meter[key]-initial[key]:.2f}' for key in ('wall_hours','occupied_hours','unknown_hours')))
    night = Path('experiments/q38/night23')
    if night.is_dir():
        lines.append('\n## Qwen3.8-27B matched-patch trial (synthetic only; no deployment)')
        if (night/'status.json').is_file():
            state = read(night/'status.json')
            lines.append(f"Last stage: {state['stage']} at {state['utc']} UTC; seed={state.get('seed')}, step={state.get('step')}")
        if (night/'report.json').is_file():
            report = read(night/'report.json')
            lines.append(f"Selected on development only: {report['winner']}; peak GPU {report['peak_gib']:.2f} GiB")
            for name,variants in report['results'].items():
                for mode,r in variants.items():
                    lines.append(f"- {name}/{mode}: balanced={r['balanced']:.1%}, recall={r['recall']:.1%}, specificity={r['specificity']:.1%}, misses={r['misses']}, false alerts={r['false_alerts']}, order flips={r['flip']:.1%}, complete triples={r['triples_correct']}/{r['n']//3}")
            a,b = (report['results'][key]['code'] for key in ('candidate','base'))
            lines.append(f"Code-only vs frozen: {(a['balanced']-b['balanced'])*100:+.2f} pp balanced accuracy, {a['misses']-b['misses']:+d} misses, {a['false_alerts']-b['false_alerts']:+d} false alerts. No real-PR validation.")
        else:
            log=night.with_suffix('.log')
            if log.exists():
                lines.append('Incomplete; check progress or errors: '+tail(log)[:220])
        return '\n'.join(lines)+'\n'
    lines.append('\n## Calibration decisions (not production approvals)')
    for folder in sorted(EXP.glob('stage2c_rsi_*')):
        gate = folder/'rsi_gate_decision.json'
        if not gate.exists():
            lines.append(f'- {folder.name}: no final gate yet')
            continue
        rec = read(gate)
        p,s = rec.get('candidate_cal') or {},rec.get('candidate_sft_cal') or {}
        lines.append(f"- {folder.name}: {rec['decision']}; ranking={p.get('pairwise_acc')}, log loss={s.get('log_loss')}, pair flip={p.get('order_flip_rate')}, single flip={s.get('order_flip_rate')}")
        lines.extend('  '+reason[:200] for reason in rec.get('reasons',[]))
    lines.append('\n## Other experiments')
    for file in ['stage2b_hunk_decision/v35_review/report.json','blend_e1/sweep/review.json',
                 'stage2c_rsi_consistency_lr5/review.json','temperature_e2/report.json',
                 'looped_qwen3_v1/review.json','grounded_v1/report.json']:
        path = EXP/file
        status = 'no result yet'
        if path.is_file():
            info = read(path)
            status = info.get('status') or info.get('decision') or 'inspect report'
        lines.append(f'- {file}: {status}')
    lines.append('\n## Last observed progress (may include finished jobs)')
    for path in [Path('rsi_consistency.log'),STATUS.parent/'direction/train.log',Path('blend_watch.log'),
                 Path('experiments/lr5/queue.log'),EXP/'stage2c_rsi_consistency_lr5/train.log',
                 Path('temperature_e2.log'),Path('loop_queue.log'),EXP/'looped_qwen3_v1/training.log',Path('grounded_queue.log')]:
        if not path.is_file():
            continue
        elapsed = int((now.timestamp()-path.stat().st_mtime)/60)
        text = tail(path)
        warning = ''
        if any(v in text for v in ('Error:', 'Traceback','timed out')):
            warning = 'CHECK ERROR: '
        if elapsed>=40 and re.search(r'ep \d+/\d+ step ',text):
            warning = 'CHECK PROGRESS: '
        lines.append(f'- {path} ({elapsed} min ago): {warning}{text[:145]}')
    return '\n'.join(lines)+'\n'


def main():
    parser=argparse.ArgumentParser()
    parser.add_argument('--until',type=datetime.fromisoformat)
    args=parser.parse_args()
    initial=read(METER)
    if not args.until:
        print(summary(initial,datetime.now(timezone.utc)))
        return
    deadline=args.until
    remaining=deadline.timestamp()-time.time()
    if deadline.tzinfo is None or not 0<remaining<=86400:
        raise ValueError('expected explicit offset within 24h')
    out=STATUS.parent/('morning-'+deadline.astimezone(ZONE).date().isoformat())
    out.mkdir()
    if initial.get('status')=='UNKNOWN':
        initial=None
    for _ in range(300):
        now=datetime.now(timezone.utc)
        left=deadline.timestamp()-now.timestamp()
        try:
            text=summary(initial,now)
        except (OSError,ValueError,TypeError,KeyError) as exc:
            text=f'{now.isoformat()} Incomplete telemetry: {type(exc).__name__}. Check logs.\n'
            if (out/'latest.md').exists():
                if left>0:
                    print(text,flush=True)
                    time.sleep(min(300,left))
                    continue
                text+=(out/'latest.md').read_text()
        tmp=out/'summary.tmp'
        tmp.write_text(text)
        tmp.replace(out/'latest.md')
        print(now.isoformat(),text.splitlines()[0],flush=True)
        if left<=0:
            (out/'report.md').write_text(text)
            return
        time.sleep(min(300,left))


if __name__=='__main__':
    main()
