"""H100 companion: observe every three minutes; one direction-only DoRA ablation after A/B/C reject."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import time

from lappi_consistency import ARMS, EXP, OUT, STATE, TRAIN, eligible, preflight, sample
from rsi_watch_v34 import tail

TRIAL = EXP / 'stage2c_rsi_direction'
NATIVE = Path(TRAIN[2])
LOG = STATE / 'direction'
GATES = dict.fromkeys(ARMS | {OUT.name}, 'REJECT')


def freeze(model):
    counts = dict.fromkeys(('lora_A', 'lora_B', 'lora_magnitude_vector'), 0)
    for name, p in model.named_parameters():
        if p.requires_grad:
            key, = counts.keys() & set(name.split('.'))
            counts[key] += 1
            if key == 'lora_magnitude_vector':
                p.requires_grad_(False)
    if not counts['lora_A'] or len(set(counts.values())) != 1:
        raise ValueError(counts)
    print('DoRA groups (magnitude frozen):', counts, flush=True)
    return model


def train():
    digest = hashlib.sha256(NATIVE.read_bytes()).hexdigest()
    # Audited second revision only adds per-epoch adapter/chain snapshots.
    if digest in ('6f7f7fcdec34cb64a61e5728cad487d58beec4692d69b15af2c4aaea11a23558',
                  'f0f51396517e8c71366861f8207df8640f87ca1c6278e0d95211991231be4649'):
        helper = NATIVE.with_name('lappi_dora_cache.py')
        if hashlib.sha256(helper.read_bytes()).hexdigest() != '7aca51aa8a724d7a7156ac0ddda06d6260112cf6bb41c3f07eda37ea99034f22':
            raise RuntimeError('Cache implementation changed')
    elif digest != '09683d58ec18c694a937dc29982a6b79de5ca4a12e3c5d2ded43a01c06d8131a':
        raise RuntimeError('Trainer changed; review before running')
    sys.path.insert(0, str(NATIVE.parent.resolve()))
    import peft
    import train_dpo_hard_errors as native
    original = peft.get_peft_model
    # Only wrap creation of the fresh adapter inside this isolated process.
    peft.get_peft_model = lambda *a, **kw: freeze(original(*a, **kw))
    try:
        native.main()
    finally:
        peft.get_peft_model = original


def action(state, live, completed):
    if state['phase'] == 'rsi_running':
        return 'watch_ab'
    if not eligible(state):
        return 'stop_prior_result'
    if not completed:
        return 'watch_c'
    if live['gates'] != GATES:
        return 'stop_gate'
    return 'ready' if live['ready'] else 'busy'


def record(phase, live):
    row = dict(live, phase=phase, consistency=tail(Path('rsi_consistency.log')))
    if (LOG / 'train.log').exists():
        row['direction'] = tail(LOG / 'train.log')
    print(json.dumps(row), flush=True)
    tmp = LOG / 'latest.tmp'
    tmp.write_text(json.dumps(row, indent=2))
    tmp.replace(LOG / 'latest.json')


def watch():
    LOG.mkdir(exist_ok=False)
    ready = 0
    for _ in range(960):
        state = json.loads((STATE / 'status.json').read_text())
        live = sample()
        phase = action(state, live, tail(Path('rsi_consistency.log')).startswith('Review only:'))
        record(phase, live)
        if phase.startswith('stop'):
            return
        ready = ready + 1 if phase == 'ready' else 0
        if ready == 2:
            break
        time.sleep(180)
    else:
        raise TimeoutError('48h queue expired')
    preflight()
    live = sample()
    if not live['ready'] or live['gates'] != GATES or TRIAL.exists():
        raise RuntimeError('GPU, gates or output changed')
    TRIAL.mkdir()
    cmd = ['timeout', '-k', '60s', '9h', 'python3', '-Bu', __file__, '--train', *TRAIN[3:-1], str(TRIAL)]
    (TRIAL / 'experiment.json').write_text(json.dumps(dict(frozen='lora_magnitude_vector', command=cmd)))
    with (LOG / 'train.log').open('x') as stream:
        child = subprocess.Popen(cmd, stdout=stream, stderr=subprocess.STDOUT,
                                 env=dict(os.environ, HF_HUB_OFFLINE='1', TOKENIZERS_PARALLELISM='false',
                                          PYTORCH_CUDA_ALLOC_CONF='expandable_segments:True'))
        while child.poll() is None:
            try:
                child.wait(timeout=180)
            except subprocess.TimeoutExpired:
                record('training_direction', sample())
        if child.returncode:
            record('failed_training', sample())
            raise SystemExit(child.returncode)
    decision = TRIAL / 'rsi_gate_decision.json'
    result = subprocess.run(['python3', '-B', 'gpu/scripts/lappi_rank_v35.py', 'gate', '--candidate-meta',
                             str(TRIAL / 'dpo_meta.json'), '--out-json', str(decision)], timeout=90)
    if not decision.exists() or result.returncode not in (0, 2):
        raise RuntimeError('Gate failed')
    record('manual_review', sample())


if __name__ == '__main__':
    if sys.argv[1:] == ['--watch']:
        watch()
    elif sys.argv[1:2] == ['--train']:
        del sys.argv[1]
        train()
    else:
        raise SystemExit('Use --watch')
