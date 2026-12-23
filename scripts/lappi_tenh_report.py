"""Read-only sidecar for the 10h run, also renders the earlier synthetic experiment."""
from datetime import datetime,timezone
import os
from pathlib import Path
import time
from lappi_morning import summary,read,STATUS,METER

RUN=Path('experiments/q38/tenh')
DEST=STATUS.parent/'morning-2026-12-23'
END=datetime.fromisoformat('2026-12-23T14:16:00+00:00').timestamp()


def render(initial):
    report=summary(initial,datetime.now(timezone.utc))
    lines=[report,'## Recorded patch outcomes (research only, not a deployment)']
    for name in ('banks','queue','analysis'):
        path=RUN/(name+'.json')
        if path.exists():
            row=read(path)
            lines.append(f"- {name} at {row['time']}: {row['jobs']}")
    progress=RUN/'progress.json'
    if progress.exists():
        lines.append(f'- Most recent worker update: {read(progress)}')
    lines.extend(['','Training: 3,864 same-task comparisons across seven repositories. Development: one other repository. No owner training examples used.',
                  'Historical audit: 68 comparisons/12 tasks and 26 owner comparisons/14 groups. Not independent production validation. Intervals resample tasks, not repositories.'])
    for exp in ('8b_probes','fp8_probes','utility_a','utility_b','utility_long'):
        path=RUN/exp/'audit.json'
        if not path.exists():
            continue
        result=read(path)
        lines.append(f"\n### {exp}: {result.get('selected',read(path.parent/'selection.json').get('file'))}")
        for name in ('attempt','owner'):
            m=result[name]
            lo,hi=m['task_ci']
            lines.append(f"- {name}: {m['acc']:.1%} pair accuracy, {m['task_macro']:.1%} task mean (95% interval {lo:.1%}–{hi:.1%}), repo mean {m['repo_macro']:.1%}")
            if name+'_size' in result:
                lines.append(f"  Shorter-patch baseline: {result[name+'_size']['acc']:.1%}")
    lines.append('\nNo automatic promotion. The experiment deadline does not stop instance billing.')
    return '\n'.join(lines)+'\n'


def main():
    os.umask(0o077)
    initial=read(METER)
    if initial['status']=='UNKNOWN':
        initial=None
    if not 0<END-time.time()<=36000:
        raise SystemExit('not in window')
    for _ in range(130):
        try:
            text=render(initial)
        except (ValueError,TypeError,OSError,KeyError) as exc:
            text=f'Incomplete telemetry ({type(exc).__name__}); inspect experiments/q38/tenh/queue.json and analysis.log.'
        tmp=DEST/'experiments.tmp'
        tmp.write_text(text)
        tmp.replace(DEST/'experiments.md')
        now=time.time()
        print(datetime.now(timezone.utc).isoformat(),text[:70],flush=True)
        if now>=END-960 and not (DEST/'morning.md').exists():
            (DEST/'morning.md').write_text(text)
        if now>=END:
            return
        time.sleep(min(300,END-now,END-960-now if now<END-960 else 300))


if __name__=='__main__':
    main()
