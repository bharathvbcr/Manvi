"""Strict metadata preflight for the native v3.4 gate. Install beside rsi_mine_and_gate.py."""
import json
import math
import sys

import rsi_mine_and_gate as native


def selected(meta):
    epoch = meta['best_epoch']
    if type(epoch) is not int or epoch < 1:
        raise ValueError('invalid selected epoch')
    row, = [r for r in meta['history'] if r['epoch'] == epoch]
    parity = meta['reload_parity']
    if parity['checked'] is not True or parity['passed'] is not True:
        raise ValueError('reload parity not verified')
    if not 0 <= parity['max_abs_diff'] < parity['tolerance'] or parity['n_pairs'] < 1:
        raise ValueError('invalid reload parity evidence')
    return row['cal'], row['sft_cal']


def validate(base, candidate):
    for pair, sft in (base, candidate):
        for metrics, fields, count in [(pair, ('pairwise_acc', 'mean_logit_margin', 'order_flip_rate', 'bt_loss'), 'n_pairs'),
                                       (sft, ('roc_auc', 'pr_auc', 'log_loss', 'order_flip_rate'), 'n')]:
            if type(metrics[count]) is not int or metrics[count] <= 0:
                raise ValueError('empty calibration split')
            for key in fields:
                x = metrics[key]
                if type(x) not in (int, float) or not math.isfinite(x):
                    raise ValueError(f'invalid {key}')
                if key.endswith('loss'):
                    if x < 0:
                        raise ValueError('negative loss')
                elif key != 'mean_logit_margin' and not 0 <= x <= 1:
                    raise ValueError(f'out of range: {key}')
    if base[0]['n_pairs'] != candidate[0]['n_pairs'] or base[1]['n'] != candidate[1]['n']:
        raise ValueError('calibration counts changed')


def strict_gate(args):
    meta = json.loads(args.candidate_meta.read_text())
    base = (meta['baseline_cal'], meta['baseline_sft_cal'])
    if args.compare_meta is not None:
        base = selected(json.loads(args.compare_meta.read_text()))
    candidate = selected(meta)
    validate(base, candidate)
    for tol in (args.max_safety_regression, args.max_roc_regression, args.max_logloss_regression):
        if not math.isfinite(tol) or tol < 0:
            raise ValueError('invalid tolerance')
    if candidate[1]['pr_auc'] < base[1]['pr_auc'] - args.max_roc_regression:
        report = dict(decision='REJECT', reasons=['SFT PR-AUC regression'],
                      baseline_sft_cal=base[1], candidate_sft_cal=candidate[1])
        if args.out_json:
            args.out_json.write_text(json.dumps(report, indent=2))
        print(json.dumps(report))
        sys.exit(2)
    original_gate(args)


if __name__ == '__main__':
    original_gate = native.cmd_gate
    native.cmd_gate = strict_gate
    native.main()
