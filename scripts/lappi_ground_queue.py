"""Offline, bounded Qwen3 grounded-review research job. No external inference or promotion."""
import hashlib
import json
import os
import subprocess
import sys
import time

from lappi_grounded import dataset,train
from lappi_rsi import AdapterModel
from lappi_loop_queue import DEST,EXP,available

OUT = EXP/'grounded_v1'
BASE = 'Qwen/Qwen3-8B'
PARENT = EXP/'stage2_sft/best_adapter'


def ready():
    review = DEST/'review.json'
    return (review.is_file() and json.loads(review.read_text())['status'] in ('MANUAL_REVIEW','REJECT')
            and available() and not OUT.exists())


def prepare(tok):
    data = dataset()
    for rows in data.values():
        for row in rows:
            row['prompt'] = tok.apply_chat_template([dict(role='user',content=row['prompt'])],tokenize=False,
                                                   add_generation_prompt=True,enable_thinking=False)
            if len(tok.encode(row['prompt'],add_special_tokens=False))>512 or len(tok.encode(row['answer'],add_special_tokens=False))>95:
                raise ValueError('excessive sequence length')
    return data


def verify():
    with (PARENT/'adapter_model.safetensors').open('rb') as f:
        if hashlib.file_digest(f,'sha256').hexdigest()!='7427c4864cf1f11a09124fbe694c8708148b7d7685a9d4af57f2fcd293cb8d8f':
            raise ValueError('SFT reference changed')
    config = json.loads((PARENT/'adapter_config.json').read_text())
    if config['base_model_name_or_path']!=BASE or config['peft_type']!='LORA':
        raise ValueError('unexpected parent')


def main():
    verify()
    if sys.argv[1:]==['--train']:
        if not ready():
            raise RuntimeError('host state changed')
        import torch
        torch.manual_seed(42)
        model = AdapterModel(BASE,max_new_tokens=96)
        train(model,PARENT,OUT,prepare(model.tokenizer))
        return
    subprocess.run([sys.executable,'-B','-c',
                    'from lappi_ground_queue import *; from transformers import AutoTokenizer; '
                    'print({k:len(v) for k,v in prepare(AutoTokenizer.from_pretrained(BASE,local_files_only=True)).items()})'],
                   timeout=60,check=True,env=dict(os.environ,CUDA_VISIBLE_DEVICES='',USE_TF='0',HF_HUB_OFFLINE='1'))
    if sys.argv[1:]!=['--watch']:
        return
    (EXP/'grounded_v1.claim').touch(exist_ok=False)
    print('Waiting for loop trial completion; no GPU allocated',flush=True)
    for _ in range(1440):
        if ready():
            time.sleep(30)
            if ready():
                subprocess.run(['timeout','-k','45s','2h',sys.executable,'-Bu',__file__,'--train'],
                               env=dict(os.environ,USE_TF='0',HF_HUB_OFFLINE='1',TOKENIZERS_PARALLELISM='false'),check=True)
                return
        time.sleep(180)
    raise TimeoutError('72h queue expired')


if __name__=='__main__':
    main()
