"""One diagnostic for rejected Arm A, after all scheduled GPU work. Never promotes."""
import hashlib
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import time


def fit(rows):
    # Convex in inverse temperature. Positive slope keeps the zero threshold.
    if {y for _, y in rows} != {0, 1} or not all(math.isfinite(x) for x, _ in rows):
        raise ValueError('invalid calibration fold')
    low, high = .1, 4.
    for _ in range(50):
        scale = (low + high)/2
        grad = sum(x*(1/(1+math.exp(-max(-60, min(60, scale*x))))-y) for x,y in rows)
        if grad > 0:
            high = scale
        else:
            low = scale
    return 2/(low + high)


def crossfit(rows, logits):
    groups = [r['repo'].strip().lower() for r in rows]
    if not all(groups) or len(set(groups)) < 3:
        raise ValueError('insufficient repositories')
    samples = [(x, {'clean':0, 'likely_defect':1}[r['gold_option']]) for x,r in zip(logits,rows,strict=True)]
    temps = {g:fit([s for s,other in zip(samples,groups) if g!=other]) for g in sorted(set(groups))}
    scaled = [x/temps[g] for x,g in zip(logits,groups)]
    return scaled, fit(samples), len(temps)


def settled(state, phase, sweep, lr5):
    if state.get('phase')!='review_required' or state.get('exit_code')!=0:
        return False
    if phase in ('stop_prior_result','stop_gate','manual_review') and 'PROMOTE' in state['gates'].values():
        return True
    return phase=='manual_review' and (sweep=='MANUAL_REVIEW' or
            (sweep=='NO_WINNER' and lr5 in ('REJECT','MANUAL_REVIEW')))


def ready():
    from lappi_blend import LOG, WORK, sample
    from lappi_consistency import STATE, OUT
    def status(path):
        return json.loads(path.read_text())['status'] if path.is_file() else None
    state = json.loads((STATE/'status.json').read_text())
    if state['phase']!='review_required' or state.get('exit_code')!=0:
        return False
    phase = json.loads((LOG/'latest.json').read_text())['phase']
    live = sample()
    state['gates'] = live['gates']
    return live['ready'] and settled(state,phase,status(WORK/'sweep/review.json'),
                                    status(OUT.with_name(OUT.name+'_lr5')/'review.json'))


def preflight():
    from lappi_blend import EXP, calibration
    from lappi_rank_v35 import selected, validate
    arm = EXP/'stage2c_rsi_r1_caldpo'
    meta = json.loads((arm/'dpo_meta.json').read_text())
    gate = json.loads((arm/'rsi_gate_decision.json').read_text())
    candidate = selected(meta)
    baseline = meta['baseline_cal'],meta['baseline_sft_cal']
    validate(baseline,candidate)
    if (meta['best_epoch']!=2 or gate['decision']!='REJECT' or len(gate['reasons'])!=1
            or not gate['reasons'][0].startswith('sft_cal log_loss regressed')
            or gate['candidate_cal']!=candidate[0] or gate['candidate_sft_cal']!=candidate[1]):
        raise ValueError('unexpected arm A decision')
    source = arm/'dpo_adapter'
    for path, digest in [(source,'a3d915a8af61076847454f8ee66ac32ca2cd3f6b1c9eca6b825a57648cdc9c47'),
                         (EXP/'stage2_sft/best_adapter','7427c4864cf1f11a09124fbe694c8708148b7d7685a9d4af57f2fcd293cb8d8f')]:
        with (path/'adapter_model.safetensors').open('rb') as f:
            if hashlib.file_digest(f,'sha256').hexdigest()!=digest:
                raise ValueError('adapter changed')
    pairs, rows = calibration()
    crossfit(rows,[0.]*len(rows))
    print('Verified epoch 2 source, gate and calibration rows:', len(rows),flush=True)
    return source,meta,baseline,candidate,pairs,rows


def evaluate(dest, idle_check=ready):
    from lappi_blend import MODEL, measure
    from lappi_scoring import dual_order_clean_margin, load_peft_with_chain, summarize_sft_scores
    from transformers import AutoTokenizer, AutoModelForCausalLM
    import torch
    source,meta,baseline,candidate,pairs,rows = preflight()
    if not idle_check():
        raise SystemExit('GPU or queue state changed')
    tok = AutoTokenizer.from_pretrained(MODEL,local_files_only=True)
    a,b = [tok.encode(x,add_special_tokens=False) for x in (' A',' B')]
    if len(a)!=1 or len(b)!=1 or a==b:
        raise ValueError('invalid answer tokens')
    # Match the original trainer before PEFT computes and merges its FP32 deltas.
    torch.backends.cuda.matmul.allow_tf32 = True
    torch.backends.cudnn.allow_tf32 = True
    ids = torch.tensor(a+b,device='cuda')
    base = AutoModelForCausalLM.from_pretrained(MODEL,local_files_only=True,torch_dtype=torch.bfloat16,
                                               device_map={'':0},attn_implementation='sdpa')
    model,chain = load_peft_with_chain(base,source)
    if chain!=meta['adapter_chain']:
        raise ValueError('chain mismatch')
    model.eval()
    report = {'status':'DIAGNOSTIC_ONLY','method':'leave-one-repository-out temperature'}
    from contextlib import nullcontext
    with torch.inference_mode():
        for name,expected,scope in [('sft',baseline,model.disable_adapter()),('epoch2',candidate,nullcontext())]:
            cache = {}
            def score(text):
                if text not in cache:
                    z,_,flip = dual_order_clean_margin(model,tok,text,ids,meta['max_seq_len'],'cuda')
                    cache[text] = (z.item(),flip)
                    if len(cache)%50==0:
                        print(name,len(cache),flush=True)
                return cache[text]
            with scope:
                actual = measure(score,pairs,rows)
            if actual!=expected:
                raise ValueError(f'{name} raw metrics differ: {actual}')
            logits, flips = zip(*(cache[r['context']] for r in rows))
            adjusted,temp,n = crossfit(rows,[-z for z in logits])
            report[name] = dict(raw=actual,folds=n,temperature_for_future_eval=temp,
                                out_of_fold=summarize_sft_scores(rows,adjusted,list(flips)))
    report['delta_oof_loss'] = report['epoch2']['out_of_fold']['log_loss']-report['sft']['out_of_fold']['log_loss']
    with (dest/'report.json').open('x') as f:
        json.dump(report,f,indent=2,allow_nan=False)
    print(report)


def main():
    from lappi_blend import WORK
    dest = WORK.parent/'temperature_e2'
    if sys.argv[1:]==['--evaluate']:
        evaluate(dest)
        return
    preflight()
    if sys.argv[1:]!=['--watch']:
        return
    dest.mkdir()
    print('Waiting for the current queue to finish; no GPU allocated',flush=True)
    consecutive = 0
    for _ in range(1080):
        consecutive = consecutive+1 if ready() else 0
        if consecutive>=2:
            subprocess.run(['timeout','-k','45s','75m',sys.executable,'-Bu',__file__,'--evaluate'],
                           env=dict(os.environ,HF_HUB_OFFLINE='1',USE_TF='0'),check=True)
            return
        time.sleep(180)
    raise TimeoutError('54h queue window ended')


if __name__=='__main__':
    main()
