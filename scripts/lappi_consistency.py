"""One bounded fallback trial for Lappi. Run in lappi-pr-data beside rsi_watch_v34.py."""
import json
import os
from pathlib import Path
import subprocess
import sys
import time

from rsi_watch_v34 import EXP, STATE, sample

ROOT = Path('datasets/v3/cloud_safe')
DATA = ROOT / 'pairwise_ranking_rsi_r1'
OUT = EXP / 'stage2c_rsi_consistency'
ARMS = {'stage2c_rsi_r1_caldpo', 'stage2c_rsi_r1_hybrid'}
TRAIN = ['python3', '-Bu', 'gpu/scripts/train_dpo_hard_errors.py',
         '--data-dir', str(DATA), '--init-adapter', str(EXP / 'stage2_sft/best_adapter'),
         '--sft-cal-jsonl', str(ROOT / 'calibration.jsonl'),
         '--sft-replay-jsonl', str(DATA / 'sft_rsi_train.jsonl'),
         '--sft-replay-ratio', '0.5', '--sft-weight', '1', '--epochs', '1',
         '--lr', '7e-6', '--beta', '1', '--lambda-order', '1', '--bt-weight', '0.1',
         '--seed', '42', '--out-dir', str(OUT)]


def groups(paths):
    keys = set()
    for path in paths:
        count = 0
        with path.open() as stream:
            for line in stream:
                row = json.loads(line)
                if row.get('is_private') is not False or not row.get('group_key'):
                    raise ValueError(f'unsafe or ungrouped row: {path}')
                keys.add(row['group_key'])
                count += 1
        if not count:
            raise ValueError(f'empty split: {path}')
    return keys


def preflight(command=None):
    train = groups([DATA / 'train.jsonl', DATA / 'sft_rsi_train.jsonl'])
    cal = groups([DATA / 'calibration.jsonl', ROOT / 'calibration.jsonl'])
    test = groups([DATA / 'test.jsonl', *(ROOT / f'test_{s}.jsonl' for s in ('owner', 'owner_strict', 'mswe_pairs', 'r1'))])
    if train & (cal | test) or cal & test:
        raise ValueError('cross-split group overlap')
    print('Disjoint groups train/cal/test:', len(train), len(cal), len(test), flush=True)
    subprocess.run((TRAIN if command is None else command) + ['--dry-run'], check=True, timeout=90, env=dict(os.environ, CUDA_VISIBLE_DEVICES=''))


def eligible(status):
    return (status.get('phase') == 'review_required' and status.get('exit_code') == 0
            and status.get('gates') == dict.fromkeys(ARMS, 'REJECT'))


def run():
    deadline = time.monotonic() + 36 * 3600
    while time.monotonic() < deadline:
        state = json.loads((STATE / 'status.json').read_text())
        if state['phase'] != 'rsi_running':
            if not eligible(state):
                print('Skipped: prior run did not finish with two rejections')
                return
            preflight()
            for _ in range(2):
                time.sleep(30)
                live = sample()
                if not live['ready'] or live['gates'] != state['gates'] or OUT.exists():
                    raise RuntimeError('GPU busy, existing output, or gate state changed')
            print('Starting consistency trial:', TRAIN, flush=True)
            subprocess.run(['timeout', '-k', '60s', '9h', *TRAIN], check=True,
                           env=dict(os.environ, HF_HUB_OFFLINE='1', TOKENIZERS_PARALLELISM='false',
                                    PYTORCH_CUDA_ALLOC_CONF='expandable_segments:True'))
            result = subprocess.run(['python3', '-B', 'gpu/scripts/lappi_rank_v35.py', 'gate',
                                     '--candidate-meta', str(OUT / 'dpo_meta.json'),
                                     '--out-json', str(OUT / 'rsi_gate_decision.json')], timeout=90)
            if result.returncode not in (0, 2):
                result.check_returncode()
            print('Review only:', json.loads((OUT / 'rsi_gate_decision.json').read_text())['decision'])
            return
        time.sleep(60)
    raise TimeoutError('prior RSI run still active')


if __name__ == '__main__':
    preflight()
    if sys.argv[1:] == ['--queue']:
        (STATE / 'consistency.claim').touch(exist_ok=False)
        print('Waiting for two rejections; no GPU allocated', flush=True)
        run()
