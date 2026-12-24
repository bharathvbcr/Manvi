"""Serial, bounded shadow experiments in lappi-pr-data. Never auto-deploy."""
from datetime import datetime, timezone
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time
from lappi_consistency import EXP, ROOT, STATE, TRAIN, groups, sample
from lappi_rsi import save

RUN = EXP/'priority_v1'
BAL = EXP/'stage2c_rsi_r1_balanced_beta1'
META = BAL/'dpo_meta.json'
STAGES = [('balanced',90),('grounded',120),('temperature',75),('screen',90),('loop',550),('direction',550)]


def read(path):
    return json.loads(path.read_text())


def idle():
    return sample()['ready'] and shutil.disk_usage('.').free > 40*2**30


def preflight():
    from lappi_ground_queue import verify
    verify()
    for file, expected in [('train_dpo_hard_errors.py','f0f51396517e8c71366861f8207df8640f87ca1c6278e0d95211991231be4649'),
                           ('lappi_rank_v35.py','da0a4fbe2f11d4dfc43ce9c73c6d1d6b2c1f26556f085d73d1b83db464264586'),
                           ('eval_and_calibrate.py','0a751bd3ef5613d2f01cb6ca03cc8f65ca3f75ee201bd637e373e92fcedc7900')]:
        if hashlib.sha256((Path('gpu/scripts')/file).read_bytes()).hexdigest()!=expected:
            raise ValueError('changed '+file)
    data = ROOT/'pairwise_ranking_rsi_r1_balanced'
    train = groups([data/'train.jsonl',data/'sft_rsi_train.jsonl'])
    cal = groups([data/'calibration.jsonl', ROOT/'calibration.jsonl'])
    test = groups([data/'test.jsonl',*(ROOT/f'test_{s}.jsonl' for s in ('owner','owner_strict','r1','mswe_pairs'))])
    if train & (cal|test) or cal & test:
        raise ValueError('group leakage')
    for s in ('calibration.jsonl','test.jsonl'):
        if (data/s).read_bytes()!=(ROOT/'pairwise_ranking'/s).read_bytes():
            raise ValueError('changed evaluation population')
    print('Verified trainer, SFT, split groups',len(train),len(cal),len(test),flush=True)


def gate(folder, dest):
    from lappi_rank_v35 import selected,validate
    meta = read(folder/'dpo_meta.json')
    base = meta['baseline_cal'],meta['baseline_sft_cal']
    pair,sft = selected(meta)
    validate(base,(pair,sft))
    if (pair['n_pairs'],sft['n'])!=(144,351) or Path(meta['out_adapter'])!=folder/'dpo_adapter':
        raise ValueError('unexpected candidate')
    if meta['adapter_chain']!=[str(EXP/'stage2_sft/best_adapter')]:
        raise ValueError('wrong parent')
    result = subprocess.run([sys.executable,'-B','gpu/scripts/lappi_rank_v35.py','gate',
                             '--candidate-meta',str(folder/'dpo_meta.json'),'--out-json',str(dest)],timeout=90)
    verdict = read(dest)['decision']
    if (result.returncode,verdict) not in ((0,'PROMOTE'),(2,'REJECT')):
        raise RuntimeError('gate status mismatch')
    return verdict=='PROMOTE' and pair['pairwise_acc']>base[0]['pairwise_acc'] and sft['pair_correct_pc']>=base[1]['pair_correct_pc']


def stage(name):
    sys.path.insert(0,str(Path('gpu/scripts').resolve()))
    if not idle():
        raise RuntimeError('GPU busy or insufficient space')
    if name=='balanced':
        if not gate(BAL,RUN/'balanced_gate.json'):
            return 'REJECT'
        subprocess.run([sys.executable,'-Bu','gpu/scripts/eval_and_calibrate.py','--base-model','Qwen/Qwen3-8B',
                        '--adapter-dir',str(BAL/'dpo_adapter'),'--data-dir',str(ROOT),'--baseline-json',
                        'results/baselines/baseline_results.json','--n-boot','2000','--out-json',str(RUN/'balanced_eval.json')],check=True)
        return 'HISTORICAL_BENCHMARK_ONLY'
    if name=='grounded':
        from lappi_ground_queue import BASE,PARENT,OUT,prepare,train,AdapterModel
        import torch
        torch.manual_seed(42)
        model = AdapterModel(BASE,max_new_tokens=96)
        train(model,PARENT,OUT,prepare(model.tokenizer))
        return read(OUT/'report.json')['status']
    if name=='temperature':
        from lappi_temperature import evaluate
        evaluate(EXP/'temperature_e2',idle_check=idle)
        return 'DIAGNOSTIC_ONLY'
    if name=='screen':
        from lappi_screen import screen
        return screen(RUN)
    if name=='loop':
        from lappi_loop_queue import check,execute,DEST
        if read(RUN/'screen.json')['status']!='RUN_LOOP':
            return 'SKIP_COST'
        check()
        if not idle():
            raise RuntimeError('GPU busy')
        execute()
        return read(DEST/'review.json')['status']
    if name=='direction':
        from lappi_consistency import preflight as check
        check()
        trial=RUN/'direction_retry'
        cmd=[sys.executable,'-Bu','lappi_direction.py','--train',*TRAIN[3:-1],str(trial)]
        if trial.exists() or not idle():
            raise RuntimeError('trial exists or GPU busy')
        subprocess.run(cmd,check=True)
        return 'MANUAL_REVIEW' if gate(trial,RUN/'direction_gate.json') else 'REJECT'
    raise ValueError(name)


def record(results):
    tmp=RUN/'status.tmp'
    tmp.write_text(json.dumps(dict(time=datetime.now(timezone.utc).isoformat(),jobs=results),indent=2))
    tmp.replace(RUN/'status.json')


def watch():
    preflight()
    RUN.mkdir()
    jobs={name:'QUEUED' for name,_ in STAGES}
    deadline=time.monotonic()+36*3600
    for name,minutes in STAGES:
        if name=='loop' and jobs['screen']!='RUN_LOOP':
            jobs[name]='SKIP_NO_EVIDENCE'
            continue
        if name=='direction' and jobs['balanced']!='REJECT':
            jobs[name]='SKIP_NO_NEED_OR_INCOMPLETE'
            continue
        consecutive=0
        while time.monotonic()<deadline:
            jobs[name]='WAITING_FOR_GPU_AND_META'
            record(jobs)
            free = idle()
            if not META.exists() and name=='balanced' and free and consecutive:
                jobs[name]='FAILED_MISSING_METADATA'
                break
            consecutive=consecutive+1 if free else 0
            if consecutive>=2:
                break
            time.sleep(90)
        if jobs[name]=='FAILED_MISSING_METADATA':
            continue
        if time.monotonic()+minutes*60>deadline:
            jobs[name]='SKIP_DEADLINE'
            continue
        jobs[name]='RUNNING'
        record(jobs)
        with (RUN/(name+'.log')).open('x') as stream:
            code=subprocess.run(['timeout','-k','45s',str(minutes)+'m',sys.executable,'-Bu',__file__,'--stage',name],
                                env=dict(os.environ,HF_HUB_OFFLINE='1',USE_TF='0',TOKENIZERS_PARALLELISM='false',OMP_NUM_THREADS='3'),
                                stdout=stream,stderr=subprocess.STDOUT).returncode
        result=RUN/(name+'.json')
        jobs[name]=read(result)['status'] if code==0 and result.is_file() else f'FAILED_{code}'
        record(jobs)
    record(jobs)


if __name__=='__main__':
    if sys.argv[1:]==['--watch']:
        with (STATE/'priority.lock').open('a') as lock:
            fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
            watch()
    elif len(sys.argv)==3 and sys.argv[1]=='--stage' and sys.argv[2] in dict(STAGES):
        name=sys.argv[2]
        if read(RUN/'status.json')['jobs'][name]!='RUNNING':
            raise RuntimeError('not scheduled')
        preflight()
        status=stage(name)
        save(RUN/(name+'.json'),dict(status=status))
    else:
        preflight()
