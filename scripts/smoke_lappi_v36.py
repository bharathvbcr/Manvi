"""Offline CPU smoke: exercise the native trainer with a tiny disposable Qwen3."""
import json
from pathlib import Path
import sys
import tempfile
from unittest.mock import patch

import peft
import torch
import transformers
looped = sys.argv[1:] == ['--looped']
if looped:
    import train_lappi_looped as trainer
else:
    import train_dpo_hard_errors as trainer


torch.set_num_threads(2)
torch.manual_seed(1)
with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    base, adapter, out = root / 'base', root / 'adapter', root / 'out'
    model = transformers.Qwen3ForCausalLM(transformers.Qwen3Config(
        vocab_size=32, hidden_size=32, intermediate_size=64, num_hidden_layers=36 if looped else 1,
        num_attention_heads=2, num_key_value_heads=2, head_dim=16, eos_token_id=2, pad_token_id=0))
    model.save_pretrained(base)
    peft.get_peft_model(model, peft.LoraConfig(r=2, target_modules=['q_proj'],
                        task_type='CAUSAL_LM')).save_pretrained(adapter)
    for split, n in [('train', 9), ('calibration', 3)]:
        rows = [dict(better_context=f'{split}{i}', worse_context='common'+split,
                     group_key=split, is_private=False) for i in range(n)]
        (root / f'{split}.jsonl').write_text(''.join(json.dumps(r)+'\n' for r in rows))
    for split in ('anchor', 'held'):
        rows = [dict(context=split+label, gold_option=label, group_key=split, is_private=False)
                for label in ('likely_defect', 'clean')]
        (root / split).write_text(''.join(json.dumps(r)+'\n' for r in rows))
    sys.argv = ['trainer', '--model', str(base), '--init-adapter', str(adapter), '--data-dir', tmp,
                '--out-dir', str(out), '--sft-replay-jsonl', str(root/'anchor'), '--sft-replay-ratio', '.35',
                '--sft-cal-jsonl', str(root/'held'), '--epochs', '2', '--grad-accum', '8']
    with patch.object(transformers.AutoTokenizer, 'from_pretrained') as tok:
        tok.return_value.encode.side_effect = lambda s, **kw: [3 if s == ' A' else 4]
        tok.return_value.side_effect = lambda text, **kw: {'input_ids': [5 + ord(c) % 25 for c in text]}
        src = Path(trainer.__file__).read_text().replace('else "mps"', 'else "cpu"')
        exec(compile(src, trainer.__file__, 'exec'), vars(trainer))
        trainer.main()
    meta = json.loads((out / 'dpo_meta.json').read_text())
    assert meta['optimizer_updates'] == 4 and meta['reload_parity']['passed']
    print('CPU hybrid train/reload passed')
