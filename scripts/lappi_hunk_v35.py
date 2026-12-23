"""One frozen-backbone refinement experiment, run after the native pipeline."""
import argparse
import copy
import json
import math
from pathlib import Path

import torch
import train_hunk_decision_lora as h

ROOT = Path('gpu/exp/qwen3-8b-v3.2/stage2b_hunk_decision')
SOURCE = ROOT / 'best_adapter'
OUT = ROOT / 'v35_review'
DATA = Path('datasets/v3/cloud_safe/hunk_decision')


def checked_rows():
    train, cal, test = [h.load_jsonl(DATA / f'{name}.jsonl') for name in ('train', 'calibration', 'test')]
    for rows in (train, cal, test):
        if not rows or any(r['is_private'] is not False for r in rows):
            raise ValueError('missing split or private data')
    for key in ('id', 'group_key', 'context', 'diff_hash'):
        seen = set()
        for rows in (train, cal, test):
            keys = {r[key] for r in rows}
            if not all(keys) or keys & seen:
                raise ValueError('overlap or missing ' + key)
            seen.update(keys)
    return train, *h.stratified_split_two(cal, seed=42)


def group_scores(rows, logits, temp):
    groups = {}
    for row, (v, k, s) in zip(rows, logits, strict=True):
        if not all(math.isfinite(x) for x in [v, *k, *s]):
            raise ValueError('invalid head outputs')
        pv = 1 / (1 + math.exp(-max(-30, min(30, v/temp))))
        sev = h.corn_expected_severity(pv, s)
        kind = max(range(len(k)), key=k.__getitem__)
        group = groups.setdefault(row['group_key'], [0, 0, 0])
        group[0] += 1
        group[1] += int(kind == h.KIND_TO_IDX[row['gold_kind']])
        group[2] += abs(sev - h.SEVERITY_TO_IDX[row['gold_severity']])
    n = len(groups)
    return dict(groups=n, kind_acc=sum(k / count for count, k, _ in groups.values()) / n,
                severity_mae=sum(s / count for count, _, s in groups.values()) / n)


def ordinal_loss(logits, severity):
    """Per-row CORN loss, averaging only thresholds the row reaches."""
    steps = torch.arange(logits.shape[1], device=logits.device)[None,:]
    active = steps < severity[:,None]
    target = (steps+1 < severity[:,None]).to(logits.dtype)
    loss = torch.nn.functional.binary_cross_entropy_with_logits(logits,target,reduction='none')
    return (active*loss).sum(1)/active.sum(1).clamp_min(1)


def frozen_features(model, tok, texts, length, device, budget=8192, serial=False):
    """Deduplicate exact token sequences, bound padding and restore original order."""
    if model.training or any(p.requires_grad for p in model.parameters()):
        raise ValueError('feature sharing requires frozen eval model')
    indices = {}
    for i,text in enumerate(texts):
        key = tuple(h.tokenize_clipped(tok,text,length))
        if not key or len(key)>budget:
            raise ValueError('invalid token count')
        indices.setdefault(key,[]).append(i)
    seqs = sorted(indices,key=len,reverse=True)
    pad = tok.pad_token_id if tok.pad_token_id is not None else 0
    result = None
    offset = 0
    cap = 1 if serial else 8
    checked = False
    with torch.no_grad():
        while offset<len(seqs):
            batch = seqs[offset:offset+min(cap,budget//len(seqs[offset]))]
            if len(batch)>1:
                try:
                    values = h.extract_last_hidden_batch(model,batch,pad,device).cpu()
                except torch.cuda.OutOfMemoryError:
                    cap = max(1,len(batch)//2)
                    torch.cuda.empty_cache()
                    continue
            if len(batch)==1 or not checked:
                reference = torch.stack([h.extract_last_hidden(model,torch.tensor([s],device=device))[0].cpu()
                                         for s in batch])
                if len(batch)>1:
                    checked = True
                    if not torch.allclose(values,reference,rtol=1e-3,atol=1e-3):
                        print('Batch parity outside tolerance; using serial features',flush=True)
                        cap = 1
                values = reference
            if not torch.isfinite(values).all():
                raise FloatingPointError('invalid feature')
            if result is None:
                result = torch.empty(len(texts),values.shape[-1])
            for key,value in zip(batch,values,strict=True):
                result[indices[key]] = value
            offset += len(batch)
    if result is None:
        raise ValueError('no examples')
    print('Frozen train features:',len(texts),'unique:',len(seqs),'final batch cap:',cap,flush=True)
    return result


def refine(heads, features, rows, verify_temp=1.0):
    # Frozen verify/option outputs. Emphasize rare classes and the incumbent's errors.
    kind = torch.tensor([h.KIND_TO_IDX[r['gold_kind']] for r in rows])
    sev = torch.tensor([h.SEVERITY_TO_IDX[r['gold_severity']] for r in rows])
    with torch.no_grad():
        v, k, s = heads.forward_hunk(features)
        estimate = torch.sigmoid(v / verify_temp) * (1 + torch.sigmoid(s).cumprod(1).sum(1))
        kind_error = k.argmax(1) != kind
        severity_error = estimate.round() != sev
        hard = kind_error | severity_error
    candidate = copy.deepcopy(heads).requires_grad_(False)
    candidate.head_kind.requires_grad_(True)
    candidate.head_severity.requires_grad_(True)
    params = [p for p in candidate.parameters() if p.requires_grad]
    opt = torch.optim.AdamW(params, lr=2e-5)
    weights = []
    for label, error in ((kind, kind_error), (sev, severity_error)):
        freq = label.bincount()[label].float()
        # Tempered effective-number weighting. Avoid multiplying one head's
        # gradients just because the other head made a mistake.
        effective = -torch.expm1(freq * math.log(.999))
        scale = (effective.mean() / effective).sqrt().clamp(.7, 2) * (1 + error.float())
        weights.append(scale / scale.mean())
    for batch in torch.randperm(len(rows), generator=torch.Generator().manual_seed(42)).split(32):
        _, logits, ordinal = candidate.forward_hunk(features[batch])
        loss = (torch.nn.functional.cross_entropy(logits, kind[batch], reduction='none') * weights[0][batch]).mean()
        real = sev[batch] > 0
        if real.any():
            losses = ordinal_loss(ordinal[real], sev[batch][real])
            loss = loss + (losses * weights[1][batch][real]).mean()
        opt.zero_grad()
        loss.backward()
        torch.nn.utils.clip_grad_norm_(params, 1, error_if_nonfinite=True)
        opt.step()
    return candidate.eval(), int(hard.sum())


def blind_context(row):
    # Claim-derived labels: remove reviewer prose, title, repo and static signals.
    text = row['context']
    if text.count('\n## diff_hunk\n') != 1 or text.count('\n\n## screener_candidate\n') != 1:
        raise ValueError('ambiguous hunk boundaries')
    patch = text.partition('\n## diff_hunk\n')[2].partition('\n\n## screener_candidate\n')[0]
    if not patch.strip() or not patch.startswith('diff --git '):
        raise ValueError('missing diff')
    return '## diff_hunk\n' + patch


def routing_errors(rows, predicted):
    # Existing review categories are routing proxies, not independently verified defects.
    actual = [r['gold_kind'] == 'security_vuln' for r in rows]
    if not 0 < sum(actual) < len(rows):
        raise ValueError('security routing requires both classes')
    flags = [kind == h.KIND_TO_IDX['security_vuln'] for kind in predicted]
    errors = [(y, p) for y, p in zip(actual, flags, strict=True) if y != p]
    return dict(positives=sum(actual), total=len(rows), missed=sum(y for y, _ in errors),
                unnecessary=sum(p for _, p in errors))


def routing_guard(old, new):
    return (0 < old['positives'] == new['positives'] < old['total'] == new['total']
            and 0 <= new['missed'] <= old['missed'] <= old['positives']
            and 0 <= new['unnecessary'] <= old['unnecessary'] <= old['total']-old['positives'])


def blind_metrics(heads, x, rows, temp):
    from sklearn.metrics import f1_score, roc_auc_score
    with torch.no_grad():
        v, k, s = heads.forward_hunk(x)
        logits = list(zip(v.tolist(), k.tolist(), s.tolist(), strict=True))
    report = group_scores(rows, logits, temp)
    report['kind_macro_f1'] = float(f1_score([h.KIND_TO_IDX[r['gold_kind']] for r in rows],
                                            k.argmax(1).tolist(), average='macro', zero_division=0))
    report['verify_auc'] = float(roc_auc_score([r['is_real_issue'] for r in rows], v.tolist()))
    if not all(math.isfinite(n) for n in report.values()):
        raise ValueError('invalid blind metrics')
    report['security_routing'] = routing_errors(rows, k.argmax(1).tolist())
    return report


def blind_guard(old, new):
    return (routing_guard(old['security_routing'], new['security_routing'])
            and old['groups'] == new['groups'] > 0 and new['kind_macro_f1'] >= old['kind_macro_f1']
            and new['kind_acc'] >= old['kind_acc'] and new['severity_mae'] <= old['severity_mae']
            and new['verify_auc'] >= old['verify_auc'])


def eligible(base, new):
    higher = ('kind_macro_f1', 'kind_acc', 'severity_exact_acc', 'verify_auroc', 'verify_pr_auc',
              'verify_f2_tuned', 'verify_f1', 'option_top1_acc', 'option_mrr')
    lower = ('severity_mae', 'verify_ece', 'verify_log_loss', 'sycophancy_fpr')
    for key in higher + lower:
        for value in (base[key], new[key]):
            if type(value) not in (float, int) or not math.isfinite(value):
                raise ValueError('invalid ' + key)
    return (base['n'] == new['n'] > 0 and all(new[k] >= base[k] for k in higher)
            and all(new[k] <= base[k] for k in lower)
            and (new['kind_macro_f1'] >= base['kind_macro_f1'] + .01
                 or new['severity_exact_acc'] >= base['severity_exact_acc'] + .01))


def cached_evaluation(model, tok, rows, length, device, old, new, temps, threshold):
    """Reuse exact full-sequence features across frozen heads in this single-process job."""
    from unittest.mock import patch
    if model.training or any(p.requires_grad for p in model.parameters()):
        raise ValueError('evaluation requires a frozen backbone')
    extract = h.extract_last_hidden
    cache = {}
    hits = 0

    def cached(net, input_ids, past_key_values=None, use_cache=False, prefix_len=0):
        nonlocal hits
        if net is not model or net.training or past_key_values is not None or use_cache or prefix_len:
            raise ValueError('unexpected cached evaluation request')
        key = tuple(input_ids[0].tolist())
        if key not in cache:
            if len(cache)>=len(rows)*5 or input_ids.shape[0]!=1:
                raise ValueError('unexpected feature count')
            cache[key] = extract(net,input_ids)[0].detach().clone()
        else:
            hits += 1
        return cache[key],None

    def evaluate(head):
        return h.evaluate_split(model, head.to(device), tok, rows, length, device, temps=dict(temps),
                                f2_thresh=threshold, use_prefix_cache=False)[0]

    before, after = [], []
    with torch.inference_mode(), patch.object(h,'extract_last_hidden',cached):
        baseline = evaluate(old)
        model.eval()
        old.eval()
        new.to(device).eval()
        for row in rows:
            ids = h.tokenize_clipped(tok,row['context'],length)
            x = cached(model,torch.tensor([ids],device=device))[0]
            for head, outputs in ((old,before),(new,after)):
                v,k,s = head.forward_hunk(x)
                outputs.append((float(v),k.tolist(),s.tolist()))
        temps['T_kind'] = h.fit_temperature_1d([k for _,k,_ in after],
                                              [h.KIND_TO_IDX[r['gold_kind']] for r in rows])
        trial = evaluate(new)
    print('Frozen evaluation forwards:',len(cache),'reused:',hits,flush=True)
    return baseline, trial, before, after


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--run', action='store_true')
    args = parser.parse_args()
    train, select, conf = checked_rows()
    print('split sizes:', len(train), len(select), len(conf), flush=True)
    if not args.run:
        return
    from peft import PeftModel
    from transformers import AutoModelForCausalLM, AutoTokenizer

    history = json.loads((ROOT / 'hunk_train_history.json').read_text())
    if history['reload_parity']['passed'] is not True or int(history['args']['seed']) != 42:
        raise ValueError('unverified source or changed split')
    cfg = json.loads((SOURCE / 'head_config.json').read_text())
    if cfg['issue_kinds'] != list(h.ISSUE_KINDS) or cfg['severity_levels'] != list(h.SEVERITY_LEVELS):
        raise ValueError('incompatible head mapping')
    OUT.mkdir(exist_ok=False)
    model_name = history['args']['model']
    length = int(history['args']['max_seq_len'])
    tok = AutoTokenizer.from_pretrained(SOURCE, local_files_only=True)
    base = AutoModelForCausalLM.from_pretrained(model_name, torch_dtype=torch.bfloat16,
                                                device_map={'': 0}, attn_implementation='sdpa', local_files_only=True)
    if cfg.get('merged_soup_manifest'):
        h.apply_exact_merged_delta_soup(base, Path(cfg['merged_soup_manifest']))
    elif cfg.get('merged_init_adapter'):
        base = PeftModel.from_pretrained(base, cfg['merged_init_adapter']).merge_and_unload()
    model = PeftModel.from_pretrained(base, SOURCE).eval().requires_grad_(False)
    old = h.HunkDecisionHeads(cfg['hidden_size'])
    old.load_state_dict(torch.load(SOURCE / 'heads.pt', weights_only=True, map_location='cpu'))
    # Batch training examples only. Keep all evaluation calls on the canonical serial path.
    indices = torch.randperm(len(train), generator=torch.Generator().manual_seed(42))[:len(train)//4]
    texts = [r['context'] for r in train]+[blind_context(train[i]) for i in indices.tolist()]
    encoded = frozen_features(model,tok,texts,length,'cuda')
    features = encoded[:len(train)]
    blind_train = features.clone()
    blind_train[indices] = encoded[len(train):]
    select_x = frozen_features(model,tok,[blind_context(r) for r in select],length,'cuda',budget=length,serial=True)
    temps = dict(cfg['temperatures'])
    tv = temps['T_verify']
    new, hard = refine(old, features, train, tv)
    mixed, mixed_hard = refine(old, blind_train, train, tv)
    original_metrics = blind_metrics(old, select_x, select, tv)
    plain_metrics = blind_metrics(new, select_x, select, tv)
    mixed_metrics = blind_metrics(mixed, select_x, select, tv)
    use_mixed = (blind_guard(original_metrics, mixed_metrics) and
                 (not blind_guard(original_metrics, plain_metrics) or
                  mixed_metrics['kind_macro_f1'] > plain_metrics['kind_macro_f1']))
    if use_mixed:
        new, hard = mixed, mixed_hard
    chosen_metrics = mixed_metrics if use_mixed else plain_metrics
    blind = dict(baseline=original_metrics, native=plain_metrics, mixed=mixed_metrics,
                 selected='mixed' if use_mixed else 'native')
    (OUT/'blind.json').write_text(json.dumps(blind, indent=2, allow_nan=False))
    torch.save(new.state_dict(), OUT / 'heads.pt')
    saved = torch.load(OUT / 'heads.pt', weights_only=True, map_location='cpu')
    if any(not torch.equal(saved[k], v) for k, v in new.state_dict().items()):
        raise ValueError('head parity failed')
    new.load_state_dict(saved)

    baseline, trial, before, after = cached_evaluation(model, tok, select, length, 'cuda', old, new,
                                                       temps, cfg['verify_f2_thresh'])
    a = group_scores(select, before, temps['T_verify'])
    b = group_scores(select, after, temps['T_verify'])
    routes = [routing_errors(select, [max(range(len(k)), key=k.__getitem__) for _, k, _ in outputs])
              for outputs in (before, after)]
    ok = (routing_guard(*routes) and blind_guard(original_metrics, chosen_metrics)
          and eligible(baseline, trial) and b['kind_acc'] >= a['kind_acc']
          and b['severity_mae'] <= a['severity_mae'])
    if ok:
        cfg['temperatures'] = temps
        (OUT / 'head_config.json').write_text(json.dumps(cfg, indent=2, allow_nan=False))
    overlap = {r['group_key'] for r in select} & {r['group_key'] for r in conf}
    report = dict(baseline=baseline, candidate=trial, hard=hard, parent=str(SOURCE),
                  security_routing=dict(baseline=routes[0], candidate=routes[1]),
                  calibration_shared_groups=len(overlap), group_baseline=a, group_candidate=b,
                  decision='REVIEW' if ok else 'REJECT')
    (OUT / 'report.json').write_text(json.dumps(report, indent=2, allow_nan=False))
    print(json.dumps(report))


if __name__ == '__main__':
    main()
