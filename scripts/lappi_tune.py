"""One LR-only ablation in lappi-pr-data. Default: check only. --run never deploys."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import time


def candidate_command(train, dest):
    cmd = train.copy()
    for flag, value in [('--lr', '5e-6'), ('--out-dir', str(dest))]:
        if cmd.count(flag) != 1:
            raise ValueError(f'ambiguous {flag}')
        cmd[cmd.index(flag)+1] = value
    return cmd


def check_meta(meta, command):
    from lappi_rank_v35 import selected, validate
    base = meta['baseline_cal'], meta['baseline_sft_cal']
    current = selected(meta)
    validate(base, current)
    if (base[0]['n_pairs'], base[1]['n']) != (144, 351):
        raise ValueError('unexpected calibration population')
    for key in ('lr', 'beta', 'lambda_order', 'epochs', 'sft_replay_ratio', 'sft_weight', 'bt_weight'):
        expected = float(command[command.index('--'+key.replace('_','-'))+1])
        if type(meta[key]) not in (int, float) or meta[key] != expected:
            raise ValueError('unexpected '+key)
    if meta['merged_init_adapter'] != command[command.index('--init-adapter')+1]:
        raise ValueError('different reference adapter')
    return current


def compare(control, trial, train, cmd, gate):
    before = check_meta(control, train)
    after = check_meta(trial, cmd)
    for key in ('baseline_cal','baseline_sft_cal','adapter_chain','max_seq_len','cal_weight',
                'trainer_revision','train_pairs','unique_train_pairs','optimizer_updates'):
        if trial[key] != control[key]:
            raise ValueError('comparison mismatch: '+key)
    p,s = after
    ref, single = trial['baseline_cal'],trial['baseline_sft_cal']
    # A larger logit margin alone does not justify further GPU time.
    review = (gate == 'PROMOTE' and p['pairwise_acc'] > ref['pairwise_acc']
              and p['order_flip_rate'] <= ref['order_flip_rate']+.01
              and s['order_flip_rate'] <= single['order_flip_rate']+.01
              and s['log_loss'] <= single['log_loss']+.015
              and all(s[k] >= single[k]-.005 for k in ('roc_auc','pr_auc'))
              and s['pair_correct_pc'] >= single['pair_correct_pc'])
    return dict(status='MANUAL_REVIEW' if review else 'REJECT', native_gate=gate,
                control=before, trial=after, accuracy_delta_vs_control=p['pairwise_acc']-before[0]['pairwise_acc'],
                log_loss_delta_vs_control=s['log_loss']-before[1]['log_loss'])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--run',action='store_true')
    args = parser.parse_args()
    sys.path.insert(0,str(Path('gpu/scripts').resolve()))
    from lappi_consistency import OUT, TRAIN, preflight
    from lappi_blend import WORK, idle
    dest = OUT.with_name(OUT.name+'_lr5')
    cmd = candidate_command(TRAIN,dest)
    if dest.exists() or not idle():
        raise SystemExit('GPU not ready, earlier trials incomplete or output exists')
    sweep = WORK/'sweep/review.json'
    if json.loads(sweep.read_text())['status'] != 'NO_WINNER':
        raise SystemExit('Review the interpolation candidate first')
    control = json.loads((OUT/'dpo_meta.json').read_text())
    check_meta(control, TRAIN)
    preflight(cmd)
    print('Preflight passed:',cmd,flush=True)
    if not args.run:
        return
    time.sleep(30)
    if not idle() or json.loads(sweep.read_text())['status'] != 'NO_WINNER':
        raise SystemExit('GPU or queue state changed')
    dest.mkdir(exist_ok=False)
    (dest/'command.json').write_text(json.dumps(cmd))
    with (dest/'train.log').open('x') as log:
        subprocess.run(['timeout','-k','60s','9h',*cmd],check=True,stdout=log,stderr=subprocess.STDOUT,
                       env=dict(os.environ,HF_HUB_OFFLINE='1',TOKENIZERS_PARALLELISM='false',
                                PYTORCH_CUDA_ALLOC_CONF='expandable_segments:True'))
    meta = dest/'dpo_meta.json'
    decision = dest/'native_gate.json'
    code = subprocess.run(['python3','-B','gpu/scripts/lappi_rank_v35.py','gate','--candidate-meta',
                           str(meta),'--out-json',str(decision)],timeout=90).returncode
    gate = json.loads(decision.read_text())['decision']
    if (code,gate) not in ((0,'PROMOTE'),(2,'REJECT')):
        raise RuntimeError('invalid gate result')
    result = compare(control,json.loads(meta.read_text()),TRAIN,cmd,gate)
    (dest/'review.json').write_text(json.dumps(result,indent=2,allow_nan=False))
    print(result)


if __name__=='__main__':
    main()
