"""Paired code-only versus witness-assisted regression detection. Synthetic diagnostic only."""
import fcntl
import hashlib
import os
from pathlib import Path
import random
import subprocess
import sys
import time

from lappi_priority import EXP, RUN, STATE, idle, read
from lappi_ground_queue import BASE, OUT as PREVIOUS
from lappi_rsi import AdapterModel, save
from lappi_witness import cases, curriculum, augment, summary

SOURCE=PREVIOUS/'refined'
DEST=EXP/'witness_v2'


def check():
    if read(RUN/'status.json')['jobs']['grounded']!='SYNTHETIC_ONLY' or read(PREVIOUS/'report.json')['selected']!='refined':
        raise RuntimeError('unexpected source')
    with (SOURCE/'adapter_model.safetensors').open('rb') as f:
        if hashlib.file_digest(f,'sha256').hexdigest()!='89a156fd23ec4670eafe1a0365b9a9f42c2b3d0f49fc713c2b4a18bfdb24174e':
            raise RuntimeError('source changed')
    if DEST.exists():
        raise FileExistsError(DEST)


def prepare(tok):
    train,dev=cases()
    rows=curriculum(train)
    random.Random(42).shuffle(rows)
    def chat(prompt):
        s=tok.apply_chat_template([{'role':'user','content':prompt}],tokenize=False,add_generation_prompt=True,enable_thinking=False)
        if len(tok.encode(s,add_special_tokens=False))>512:
            raise ValueError('long prompt')
        return s
    batch=[dict(r,prompt=chat(r['prompt'])) for r in rows]
    if any(len(tok.encode(r['answer'],add_special_tokens=False))>=96 for r in batch):
        raise ValueError('long response')
    prompts={name:[chat(fn(row['prompt'])) for row in dev] for name,fn in [('code',str),('witness',augment)]}
    return batch,dev,prompts


def evaluate(model,adapter,dev,prompts):
    torch=model.torch
    tok=model.tokenizer
    tok.padding_side='left'
    net=model.load(adapter).eval()
    result={}
    with torch.inference_mode():
        for name,values in prompts.items():
            answers=[]
            for i in range(0,len(values),8):
                inputs=tok(values[i:i+8],padding=True,add_special_tokens=False,return_tensors='pt').to('cuda')
                gen=net.generate(**inputs,max_new_tokens=96,do_sample=False)
                answers.extend(tok.batch_decode(gen[:,inputs.input_ids.shape[1]:],skip_special_tokens=True))
            result[name]=summary(dev,answers)
            print(adapter.name,name,result[name],flush=True)
    return result


def run():
    import torch
    check()
    torch.manual_seed(71)
    model=AdapterModel(BASE,max_new_tokens=96)
    batch,dev,prompts=prepare(model.tokenizer)
    if not idle():
        raise RuntimeError('GPU busy')
    DEST.mkdir()
    baseline=evaluate(model,SOURCE,dev,prompts)
    save(DEST/'baseline.json',baseline)
    target=DEST/'candidate'
    print('training examples',len(batch),flush=True)
    model.train(SOURCE,batch,target)
    trial=evaluate(model,target,dev,prompts)
    save(DEST/'report.json',dict(status='SYNTHETIC_ONLY',baseline=baseline,candidate=trial))


def watch():
    check()
    with (STATE/'priority.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        print('Waiting for calibration to finish; no GPU allocated',flush=True)
        for _ in range(90):
            if idle():
                time.sleep(15)
                if idle():
                    subprocess.run(['timeout','-k','30s','90m',sys.executable,'-Bu',__file__,'--run'],check=True,
                                   env=dict(os.environ,HF_HUB_OFFLINE='1',USE_TF='0',OMP_NUM_THREADS='3'))
                    return
            time.sleep(30)
        raise TimeoutError('GPU busy for 45m')


if __name__=='__main__':
    if sys.argv[1:]==['--watch']:
        watch()
    elif sys.argv[1:]==['--run']:
        run()
    else:
        from transformers import AutoTokenizer
        check()
        batch,dev,_=prepare(AutoTokenizer.from_pretrained(BASE,local_files_only=True))
        print('Preflight:',len(batch),len(dev))
