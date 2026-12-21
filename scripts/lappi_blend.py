"""Calibration-only WiSE-FT sweep for the frozen epoch-1 DoRA snapshot. Run in lappi-pr-data."""
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import time

from lappi_consistency import EXP, ROOT, DATA, groups, sample
from lappi_direction import LOG

WORK = EXP / 'blend_e1'
SOURCE = WORK / 'source'
MODEL = 'Qwen/Qwen3-8B'
ARMS = ('base', 'half', 'quarter', 'three_quarters', 'mlp_half', 'full')
sys.path.insert(0, str(Path('gpu/scripts').resolve()))


def alpha(arm, name):
    if arm == 'mlp_half':
        if '.mlp.' not in name:
            return 1.
        return .75 if name.endswith('down_proj') else .5
    return dict(base=0., quarter=.25, half=.5, three_quarters=.75, full=1.)[arm]


def load(device):
    import torch
    from transformers import AutoModelForCausalLM
    from lappi_scoring import load_peft_with_chain
    subprocess.run(['sha256sum', '-c', str(WORK / 'SHA256SUMS')], timeout=30, check=True)
    base = AutoModelForCausalLM.from_pretrained(MODEL, local_files_only=True, torch_dtype=torch.bfloat16,
                                               device_map={'': device}, attn_implementation='sdpa')
    model, chain = load_peft_with_chain(base, SOURCE)
    if chain != [str(EXP / 'stage2_sft/best_adapter')]:
        raise ValueError(chain)
    return model.eval()


def endpoints(model, audit=False):
    import torch
    from peft.tuners.lora.layer import Linear
    from peft.tuners.lora.variants import DoraLinearVariant
    stats, pairs = {}, {}
    for name, layer in model.named_modules():
        if not isinstance(layer, Linear):
            continue
        if not layer.use_dora['default'] or layer.fan_in_fan_out:
            raise ValueError(name)
        w = layer.get_base_layer().weight.detach()
        final = DoraLinearVariant.merge_safe(layer, 'default', w.float())
        if not torch.isfinite(final).all():
            raise ValueError(name)
        if audit:
            size = w.float().norm().item()
            change = (final - w).norm().item()
            stats[name] = dict(base=size, delta=change, relative=change / size)
        else:
            pairs[name] = (w, w.clone(), final)
    if len(stats or pairs) != 252:
        raise ValueError('incomplete projection set')
    return stats if audit else pairs


def apply(pairs, arm):
    import torch
    for name, (target, base, final) in pairs.items():
        target.copy_(torch.lerp(base.float(), final, alpha(arm, name)))


def audit():
    import torch
    with torch.no_grad():
        stats = endpoints(load('cpu'), True)
    with (WORK / 'drift.json').open('x') as out:
        json.dump(stats, out, allow_nan=False)
    for proj in sorted({name.split('.')[-1] for name in stats}):
        rows = [v for k, v in stats.items() if k.endswith('.' + proj)]
        print(proj, len(rows), math.sqrt(sum(r['delta']**2 for r in rows) / sum(r['base']**2 for r in rows)))


def calibration():
    from train_dpo_hard_errors import load_jsonl
    paths = [DATA / 'calibration.jsonl', ROOT / 'calibration.jsonl']
    if groups(paths) & groups([DATA / 'train.jsonl', DATA / 'sft_rsi_train.jsonl']):
        raise ValueError('training leakage')
    pairs, singles = map(load_jsonl, paths)
    if (len(pairs), len(singles)) != (144, 351):
        raise ValueError('unexpected split')
    return pairs, singles


def measure(score, pairs, singles):
    from lappi_scoring import summarize_sft_scores
    ds, flips = [], 0
    for row in pairs:
        w, fw = score(row['better_context'])
        l, fl = score(row['worse_context'])
        ds.append(w - l)
        flips += int(fw) + int(fl)
    n = len(ds)
    metrics = dict(n_pairs=n, pairwise_acc=round(sum((d > 0) + .5 * (d == 0) for d in ds) / n, 4),
                   mean_logit_margin=round(sum(ds) / n, 4), order_flip_rate=round(flips / (2*n), 4),
                   bt_loss=round(sum(math.log1p(math.exp(-max(-30, min(30, d)))) for d in ds) / n, 4))
    z, f = zip(*(score(r['context']) for r in singles))
    return metrics, summarize_sft_scores(singles, [-v for v in z], list(f))


def rank(base, candidate):
    from lappi_rank_v35 import validate
    from train_dpo_hard_errors import checkpoint_rank_key
    validate(base, candidate)
    p, s = candidate
    safe, acc, margin, flip = checkpoint_rank_key(p, s, base[1], .005, .015, .01, base[0])
    # Require an accuracy win, not just confidence growth.
    return (acc, -s['log_loss'], flip, margin) if safe and acc > base[0]['pairwise_acc'] else None


def check_half(weights, path):
    """Check against the saved midpoint without allocating another GPU model."""
    import torch
    from safetensors import safe_open
    index = json.loads((path/'model.safetensors.index.json').read_text())['weight_map']
    shards = {}
    for key, (target, _, _) in weights.items():
        name = key.removeprefix('base_model.model.') + '.weight'
        shards.setdefault(index[name], []).append((name, target))
    for shard, entries in shards.items():
        with safe_open(path/shard, framework='pt', device='cpu') as f:
            for name, target in entries:
                saved = f.get_tensor(name)
                if not torch.equal(saved, target.cpu()):
                    # CPU and CUDA lerp may round differently. Evaluate the saved checkpoint.
                    if not torch.allclose(saved, target.cpu(), atol=1e-6, rtol=.009):
                        raise ValueError('saved midpoint differs: ' + name)
                    target.copy_(saved)


def evaluate(model, tok, split, arms, out, device='cuda'):
    from functools import lru_cache
    import torch
    from lappi_scoring import dual_order_clean_margin
    a, b = (tok.encode(t, add_special_tokens=False) for t in (' A', ' B'))
    if len(a) != 1 or len(b) != 1 or a == b:
        raise ValueError('tokenization')
    ids = torch.tensor(a + b, device=device)
    weights = endpoints(model)
    with model.disable_adapter():
        for arm in arms:
            apply(weights, arm)
            if arm == 'half':
                check_half(weights, WORK/'cpu_half/candidate')

            @lru_cache(maxsize=None)
            def score(text):
                z, _, flip = dual_order_clean_margin(model, tok, text, ids, 8192, device)
                if not math.isfinite(z.item()):
                    raise ValueError('nonfinite prediction')
                return z.item(), flip

            metrics = measure(score, *split)
            print(arm, metrics, flush=True)
            with (out / (arm + '.json')).open('x') as f:
                json.dump(metrics, f, allow_nan=False)
            if arm in ('base', 'half') and out == WORK/'sweep' and not (WORK/'cpu_half/review.json').exists():
                from lappi_fusion import SIDES, structural, summarize
                pairs, singles = split
                texts = list(dict.fromkeys([r[k] for r in pairs for k in SIDES] + [r['context'] for r in singles]))
                import numpy as np
                z = np.array([score(t)[0] for t in texts])
                fused = summarize(.8*z + .2*structural(texts), texts, pairs, singles)
                with (out / (arm + '_fusion_diagnostic.json')).open('x') as f:
                    json.dump(fused, f, allow_nan=False)
            yield arm, metrics


def sweep():
    import gc
    import torch
    from transformers import AutoTokenizer
    split = calibration()
    out = WORK / 'sweep'
    out.mkdir()
    tok = AutoTokenizer.from_pretrained(MODEL, local_files_only=True)
    with torch.no_grad():
        results = dict(evaluate(load('cuda'), tok, split, ARMS, out))
        base = results.pop('base')
        if abs(base[0]['pairwise_acc'] - .6701) > .01 or abs(base[1]['log_loss'] - .645833) > .01:
            raise ValueError('unexpected reference; inspect before selection')
        viable = [(key, arm) for arm, row in results.items() if (key := rank(base, row))]
        report = dict(status='NO_WINNER', baseline=base)
        if viable:
            winner = max(viable)[1]
            gc.collect()
            torch.cuda.empty_cache()
            reload_dir = out / 'reconstructed'
            reload_dir.mkdir()
            again = dict(evaluate(load('cuda'), tok, split, [winner], reload_dir))
            if again[winner] != results[winner]:
                raise ValueError('reconstructed metrics differ')
            report.update(status='MANUAL_REVIEW', recipe=winner, calibration=results[winner])
        (out / 'review.json').write_text(json.dumps(report, indent=2))
        print(report)


def idle():
    state = json.loads((LOG / 'latest.json').read_text())
    if state['phase'] not in ('manual_review', 'stop_prior_result', 'stop_gate'):
        return False
    live = sample()
    # No competing fallback jobs and never displace a promoted adapter.
    gates = live['gates']
    if 'PROMOTE' in gates.values():
        raise SystemExit('Existing winner; no sweep')
    from lappi_direction import GATES, TRIAL
    if gates != {**GATES, TRIAL.name: 'REJECT'} or state['phase'] != 'manual_review':
        raise RuntimeError('incomplete prior results')
    return live['ready']


def watch():
    (WORK / 'claim').touch(exist_ok=False)
    consecutive = 0
    for i in range(1200):
        consecutive = consecutive + 1 if idle() else 0
        print(time.strftime('%FT%TZ', time.gmtime()), 'idle checks', consecutive, flush=True)
        if consecutive >= 2:
            subprocess.run(['timeout', '-k', '60s', '4h', 'python3', '-Bu', __file__, 'sweep'],
                           env=dict(os.environ, HF_HUB_OFFLINE='1', USE_TF='0'), check=True)
            return
        time.sleep(180)
    raise TimeoutError('60h wait expired')


if __name__ == '__main__':
    mode, = sys.argv[1:]
    if mode == 'audit':
        audit()
    elif mode == 'watch':
        watch()
    elif mode == 'sweep' and idle():
        sweep()
    else:
        raise SystemExit('not ready')
