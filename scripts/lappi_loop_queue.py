"""Single bounded, isolated looped-Qwen3 ablation. Run in lappi-pr-data."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import time

from lappi_consistency import EXP, TRAIN, preflight
from lappi_temperature import ready

DEST = EXP/'looped_qwen3_v1'
CMD = TRAIN.copy()
CMD[2] = 'gpu/scripts/train_lappi_looped.py'
CMD[-1] = str(DEST)


def check():
    for name,digest in [(CMD[2],'05355911aa09afb9c83395a15451aafac0455b9dff8ebe4bba10571288d2ce56'),
                        ('gpu/scripts/lappi_looped.py','7f904ab3e032dd98aab03f29566e4bde349bd2649e4aa5c870e245ec0b3fa1ce')]:
        if hashlib.sha256(Path(name).read_bytes()).hexdigest()!=digest:
            raise RuntimeError('architecture or trainer changed')
    if DEST.exists():
        raise FileExistsError(DEST)
    preflight()
    subprocess.run([*CMD,'--dry-run'],check=True,timeout=90,env=dict(os.environ,CUDA_VISIBLE_DEVICES=''))


def available():
    report = EXP/'temperature_e2/report.json'
    return (report.is_file() and json.loads(report.read_text())['status']=='DIAGNOSTIC_ONLY' and ready())


def watch():
    (EXP/'looped_qwen3_v1.claim').touch(exist_ok=False)
    print('Waiting for prior jobs and temperature report; no GPU allocated',flush=True)
    for _ in range(1200):
        if available():
            time.sleep(60)
            check()
            if available():
                break
        time.sleep(180)
    else:
        raise TimeoutError('60h wait expired')
    execute()


def execute():
    DEST.mkdir()
    (DEST/'command.json').write_text(json.dumps(CMD))
    with (DEST/'training.log').open('x') as stream:
        subprocess.run(['timeout','-k','60s','9h',*CMD],stdout=stream,stderr=subprocess.STDOUT,check=True,
                       env=dict(os.environ,HF_HUB_OFFLINE='1',USE_TF='0',TOKENIZERS_PARALLELISM='false',
                                PYTORCH_CUDA_ALLOC_CONF='expandable_segments:True'))
    meta = DEST/'dpo_meta.json'
    gate = DEST/'native_gate.json'
    result = subprocess.run(['python3','-B','gpu/scripts/lappi_rank_v35.py','gate','--candidate-meta',
                             str(meta),'--out-json',str(gate)],timeout=90)
    decision = json.loads(gate.read_text())['decision']
    if (result.returncode,decision) not in ((0,'PROMOTE'),(2,'REJECT')):
        raise ValueError('invalid gate result')
    sys.path.insert(0,str(Path('gpu/scripts').resolve()))
    from lappi_looped import SPEC
    from lappi_rank_v35 import selected,validate
    metrics = json.loads(meta.read_text())
    if metrics['architecture']!=SPEC:
        raise ValueError('unexpected loop configuration')
    pair,sft = selected(metrics)
    validate((metrics['baseline_cal'],metrics['baseline_sft_cal']),(pair,sft))
    ok = (decision=='PROMOTE' and pair['pairwise_acc']>metrics['baseline_cal']['pairwise_acc']
          and sft['pair_correct_pc']>=metrics['baseline_sft_cal']['pair_correct_pc'])
    review = dict(status='MANUAL_REVIEW' if ok else 'REJECT',architecture=SPEC,cal=pair,sft_cal=sft)
    (DEST/'review.json').write_text(json.dumps(review,indent=2,allow_nan=False))
    print(review)


if __name__=='__main__':
    check()
    if sys.argv[1:]==['--watch']:
        watch()
