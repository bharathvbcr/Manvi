"""CPU-only, paired SFT vs reconstructed half update; never deploy from this probe."""
import json
import math
import os
import shutil
import time

import torch
from transformers import AutoModelForCausalLM, AutoTokenizer
from lappi_blend import WORK, MODEL, load, endpoints, apply, calibration, measure, rank
from lappi_scoring import dual_order_clean_margin

OUT = WORK / 'cpu_half'


def materialize(model, weights, path, tok):
    apply(weights, 'half')
    moved = 0
    for target, base, final in weights.values():
        if not torch.equal(target, torch.lerp(base.float(), final, .5).to(target.dtype)):
            raise ValueError('incorrect interpolation')
        moved += int(not torch.equal(target, base))
    if moved != len(weights) or not moved:
        raise ValueError('update lost to rounding')
    plain = model.unload().eval()
    if any('lora_' in n for n, _ in plain.named_parameters()):
        raise ValueError('adapter still attached')
    plain.save_pretrained(path, safe_serialization=True, max_shard_size='4GB')
    tok.save_pretrained(path)
    restored = AutoModelForCausalLM.from_pretrained(path, local_files_only=True, torch_dtype=torch.bfloat16,
                                                    attn_implementation='sdpa').eval()
    a, b = plain.state_dict(), restored.state_dict()
    if a.keys() != b.keys() or any(a[k].dtype != b[k].dtype or not torch.equal(a[k], b[k]) for k in a):
        raise ValueError('checkpoint reload mismatch')
    print('Verified', moved, 'changed projections;', len(a), 'identical reloaded tensors', flush=True)
    apply(weights, 'base')
    if not all(torch.equal(w, ref) for w, ref, _ in weights.values()):
        raise ValueError('reference mismatch')
    return plain, restored


def paired(models, tok, split, out):
    pairs, singles = split
    a, b = (tok.encode(t, add_special_tokens=False) for t in (' A', ' B'))
    if len(a) != 1 or len(b) != 1 or a == b:
        raise ValueError('invalid A/B tokens')
    ids = torch.tensor(a + b)
    texts = list(dict.fromkeys([r[k] for r in pairs for k in ('better_context','worse_context')] +
                                [r['context'] for r in singles]))
    scores = [{}, {}]
    start = time.monotonic()
    with (out / 'scores.jsonl').open('x') as stream:
        for i, text in enumerate(texts):
            for m, cache in zip(models, scores):
                z, _, flip = dual_order_clean_margin(m, tok, text, ids, 8192, 'cpu')
                if not math.isfinite(z.item()):
                    raise ValueError('invalid score')
                cache[text] = (z.item(), flip)
            print(json.dumps([i, *[c[text] for c in scores]]), file=stream, flush=True)
            if i % 5 == 0:
                print('paired', i+1, '/', len(texts), 'elapsed', round(time.monotonic()-start, 1), flush=True)
    base, half = [measure(c.__getitem__, *split) for c in scores]
    return dict(base=base, half=half, status='REVIEW' if rank(base, half) else 'REJECT')


@torch.no_grad()
def main():
    if os.getenv('CUDA_VISIBLE_DEVICES') != '' or torch.cuda.is_available() or shutil.disk_usage(WORK).free < 40*2**30:
        raise RuntimeError('requires isolated CPU and space')
    OUT.mkdir()
    split = calibration()
    tok = AutoTokenizer.from_pretrained(MODEL, local_files_only=True)
    model = load('cpu')
    print('Building midpoint', flush=True)
    path = OUT / 'staging'
    models = materialize(model, endpoints(model), path, tok)
    path.rename(OUT / 'candidate')
    result = paired(models, tok, split, OUT)
    print(result)
    (OUT / 'review.json').write_text(json.dumps(result, indent=2, allow_nan=False))


if __name__ == '__main__':
    main()
