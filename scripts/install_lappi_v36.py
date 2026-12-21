"""Apply the audited ranking fixes to a staged native trainer, test, then swap."""
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

root = Path('gpu/scripts')
target = root / 'train_dpo_hard_errors.py'
original = target.read_bytes()
if hashlib.sha256(original).hexdigest() != 'f96c7b3c57c150be4838d73247368c35ea4d7cca1121c41d5528ec0cb81fcbde':
    raise SystemExit('Unexpected native trainer version')
text = original.decode()


def change(old, new):
    global text
    if text.count(old) != 1:
        raise ValueError(old)
    text = text.replace(old, new)


helpers = '''def update_count(n, epochs, size):
    if min(n, epochs, size) < 1:
        raise ValueError('empty training schedule')
    return epochs * math.ceil(n / size)


def window_size(step, n, size):
    return min(size, n - ((step - 1) // size) * size)


def reference_scores(rows, score):
    # Only for deterministic, frozen, eval-mode reference. No persistent cache.
    cache = {}
    def cached(context):
        if context not in cache:
            value = score(context)
            if not math.isfinite(value):
                raise ValueError('nonfinite reference score')
            cache[context] = value
        return cache[context]
    values = []
    for i, row in enumerate(rows, 1):
        values.append((cached(row['better_context']), cached(row['worse_context'])))
        if i % 300 == 0 or i == len(rows):
            print(f'[reference] {i}/{len(rows)} pairs, {len(cache)} unique contexts', flush=True)
    return values


'''
change('def checkpoint_rank_key(', helpers + 'def checkpoint_rank_key(')
change('    max_flip_reg: float,\n)', '    max_flip_reg: float,\n    base_pair: dict[str, Any] | None = None,\n)')
change('    guard_ok = 1', '''    guard_ok = 1
    if base_pair and (cal_metrics['order_flip_rate'] > base_pair['order_flip_rate'] + max_flip_reg
                      or cal_metrics['pairwise_acc'] < base_pair['pairwise_acc']):
        guard_ok = 0
    if base_sft and 'pr_auc' in base_sft:
        if not sft_metrics or sft_metrics.get('pr_auc') is None or base_sft['pr_auc'] is None:
            raise ValueError('missing PR-AUC')
        if sft_metrics['pr_auc'] < base_sft['pr_auc'] - max_roc_reg:
            guard_ok = 0''')
change('            args.max_flip_regression,\n        )', '            args.max_flip_regression, base_pair=base_cal,\n        )')
change('    if sft_replay_rows:\n        verify_no_replay_leakage', '''    if not train_rows or not cal_rows or (args.sft_cal_jsonl and not sft_cal_rows):
        raise ValueError('missing required training or calibration data')
    if args.sft_replay_ratio > 0 and not sft_replay_rows:
        raise ValueError('requested SFT replay unavailable')
    if sft_replay_rows:
        verify_no_replay_leakage''')
start = text.index('    # Pre-compute frozen reference')
end = text.index('    # Separate weight_decay', start)
change(text[start:end], '''    model.eval()
    with torch.inference_mode(), model.disable_adapter():
        def score(context):
            margin, _, _ = dual_order_clean_margin(model, tok, context, ab_pair, args.max_seq_len, device)
            return float(margin.item())
        ref_zw, ref_zl = zip(*reference_scores(train_rows, score))
        base_cal = eval_pairs(model, cal_rows)
        base_sft_cal = eval_sft_split(model, sft_cal_rows)
    print(f'[reference] pairwise={base_cal} sft={base_sft_cal}', flush=True)

''')
change('"unique_train_pairs": len(ref_cache)', '"unique_train_pairs": unique_pairs,\n        "optimizer_updates": total_steps,\n        "trainer_revision": "v3.6"')
change('max(1, math.ceil((steps_per_epoch * args.epochs) / args.grad_accum))', 'update_count(steps_per_epoch, args.epochs, args.grad_accum)')
change('max(5, int(0.05 * total_steps))', 'min(total_steps - 1, max(5, int(0.05 * total_steps)))')
change('(loss / args.grad_accum).backward()', '''if not torch.isfinite(loss):
                raise FloatingPointError(f'nonfinite loss at {epoch}:{step}')
            (loss / window_size(step, len(schedule_items), args.grad_accum)).backward()''')
change('clip_grad_norm_(model.parameters(), 1.0)', 'clip_grad_norm_(model.parameters(), 1.0, error_if_nonfinite=True)')
# The score-vs-reference objective should not also measure random dropout noise.
change('lora_dropout=0.05,', 'lora_dropout=0.0,  # deterministic reference comparison')
with tempfile.TemporaryDirectory(dir=root) as tmp:
    staged = Path(tmp) / target.name
    staged.write_text(text)
    shutil.copymode(target, staged)
    env = dict(os.environ, CUDA_VISIBLE_DEVICES='', PYTHONDONTWRITEBYTECODE='1', USE_TF='0',
               PYTHONPATH=os.pathsep.join([str(Path(tmp).resolve()), str(root.resolve())]))
    subprocess.run([sys.executable, '-m', 'unittest', 'check_lappi_v36', 'test_rsi_pipeline'],
                   env=env, check=True, timeout=60)
    if target.read_bytes() != original or Path('rsi_watch/started').exists():
        raise SystemExit('trainer changed or already running')
    target.with_suffix('.pre36.bak').hardlink_to(target)
    staged.replace(target)
