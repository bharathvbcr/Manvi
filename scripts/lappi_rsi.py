"""Offline Lappi RSI. See lappi_rsi.md for the data and verifier contracts."""
import argparse
import json
import math
import random
import subprocess
from pathlib import Path

ROUNDS = 3


def validate(data):
    ids, prompts = set(), set()
    for split in ('original', 'hard', 'mine', 'dev'):
        if not data[split]:
            raise ValueError(f'Empty split: {split}')
        for row in data[split]:
            fields = ['task_id', 'prompt']
            if split in ('original', 'hard'):
                fields.append('answer')
            if any(not isinstance(row.get(k), str) or not row[k].strip() for k in fields):
                raise ValueError(f'Invalid {split} record')
            key, prompt = row['task_id'].strip(), row['prompt'].strip()
            if key in ids or prompt in prompts:
                raise ValueError(f'Duplicate task or prompt: {key}')
            ids.add(key)
            prompts.add(prompt)


def gate(old, new):
    if not old or old.keys() != new.keys() or any(
        type(v) is not bool for scores in (old, new) for v in scores.values()
    ):
        raise ValueError('Expected paired boolean results')
    wins = sum(new[k] and not old[k] for k in old)
    lost = [k for k in old if old[k] and not new[k]]
    losses = len(lost)
    n = wins + losses
    # Exact one-sided sign test, using symmetry to sum the smaller tail.
    term = tail = 1
    for i in range(1, min(losses, wins - 1) + 1):
        term = term * (n - i + 1) // i
        tail += term
    if losses >= wins:
        tail = (1 << n) - (tail if wins else 0)
    return dict(tasks=len(old), baseline=sum(old.values()), candidate=sum(new.values()),
                wins=wins, regressions=lost, p_value=tail / (1 << n),
                eligible=(100 * (wins - losses) >= len(old) and
                          20 * ROUNDS * tail <= (1 << n)))


def check(verify, task, answer):
    if not isinstance(answer, str):
        raise ValueError('Invalid generation')
    if not answer.strip():
        return False
    result = verify(task, answer)
    if type(result) is not bool:
        raise ValueError('Verifier must return a JSON boolean')
    return result


def evaluate(model, adapter, tasks, verify):
    scores = {}
    for task in tasks:
        answer, = model.generate(adapter, task['prompt'], 1)
        key = task['task_id']
        scores[key] = check(verify, key, answer)
    return scores


def mine(model, adapter, tasks, verify):
    for task in tasks:
        key, prompt = task['task_id'], task['prompt']
        greedy, = model.generate(adapter, prompt, 1)
        if check(verify, key, greedy):
            continue
        for answer in dict.fromkeys(model.generate(adapter, prompt, 4)):
            if answer != greedy and check(verify, key, answer):
                yield dict(task_id=key, prompt=prompt, answer=answer)
                break


def save(path, data):
    with path.open('x', encoding='utf-8') as f:
        json.dump(data, f, indent=2)


def run(data, incumbent, out, model, verify):
    validate(data)
    out.mkdir(parents=True, exist_ok=False)
    best = incumbent
    scores = evaluate(model, best, data['dev'], verify)
    save(out / 'baseline.json', scores)
    stale = 0
    for i in range(1, ROUNDS + 1):
        fixes = list(mine(model, best, data['mine'], verify))
        groups = min(len(data['original']) // 5, len(fixes) // 3, len(data['hard']) // 2)
        if not groups:
            print(f'Insufficient replay or verified fixes ({len(fixes)}) for a 5:3:2 batch')
            break
        rng = random.Random(i)
        batch = (rng.sample(data['original'], groups * 5) + rng.sample(fixes, groups * 3)
                 + rng.sample(data['hard'], groups * 2))
        rng.shuffle(batch)
        candidate = out / f'round-{i}'
        model.train(best, batch, candidate)
        results = evaluate(model, candidate, data['dev'], verify)
        report = gate(scores, results)
        save(out / f'report-{i}.json', dict(report, parent=str(best), scores=results,
                                           training_ids=[r['task_id'] for r in batch]))
        print(i, report, flush=True)
        if report['eligible']:
            best, scores, stale = candidate, results, 0
        else:
            stale += 1
            if stale == 2:
                break
    save(out / 'review.json', dict(incumbent=str(incumbent),
                                    candidate=str(best) if best != incumbent else None))


class AdapterModel:
    """Single-GPU causal LM with a standard PEFT LoRA adapter."""
    def __init__(self, base, *, max_new_tokens=512):
        if not 1 <= max_new_tokens <= 512:
            raise ValueError('Invalid generation budget')
        self.max_new_tokens = max_new_tokens
        import torch
        from transformers import AutoModelForCausalLM, AutoTokenizer
        from peft import PeftModel

        self.torch = torch
        self.peft = PeftModel
        self.tokenizer = AutoTokenizer.from_pretrained(base, local_files_only=True)
        self.base_path = base
        self.factory = AutoModelForCausalLM
        self.active = self.model = None

    def load(self, adapter):
        if self.active != adapter:
            # Rebuild the base to isolate saved heads/biases across rejected rounds.
            import gc
            self.active = self.model = None
            gc.collect()
            base = self.factory.from_pretrained(
                self.base_path, local_files_only=True, torch_dtype=self.torch.bfloat16).to('cuda')
            self.model = self.peft.from_pretrained(base, str(adapter), is_trainable=True,
                                                   local_files_only=True)
            self.active = adapter
        return self.model

    def encode(self, text):
        ids = self.tokenizer.encode(text, add_special_tokens=False)
        if not ids or len(ids) > 4096:
            raise ValueError('Input outside token budget')
        return ids

    def generate(self, adapter, prompt, count):
        model = self.load(adapter).eval()
        ids = self.torch.tensor([self.encode(prompt)], device='cuda')
        opts = dict(temperature=0.7, top_p=0.95) if count > 1 else {}
        with self.torch.inference_mode():
            tokens = model.generate(input_ids=ids, attention_mask=self.torch.ones_like(ids),
                                    max_new_tokens=self.max_new_tokens, do_sample=count > 1,
                                    num_return_sequences=count, **opts)
        return self.tokenizer.batch_decode(tokens[:, ids.shape[1]:], skip_special_tokens=True)

    def train(self, adapter, batch, target):
        from transformers import get_linear_schedule_with_warmup
        torch = self.torch
        model = self.load(adapter).train()
        params = [p for p in model.parameters() if p.requires_grad]
        optimizer = torch.optim.AdamW(params, lr=5e-6, weight_decay=0.0)
        schedule = get_linear_schedule_with_warmup(optimizer, math.ceil(len(batch)*0.05), len(batch))
        for row in batch:
            prompt = self.encode(row['prompt'])
            answer = self.encode(row['answer']) + [self.tokenizer.eos_token_id]
            ids = torch.tensor([prompt + answer], device='cuda')
            labels = ids.clone()
            labels[:, :len(prompt)] = -100
            optimizer.zero_grad(set_to_none=True)
            loss = model(input_ids=ids, labels=labels, use_cache=False).loss
            if not torch.isfinite(loss):
                raise ValueError('Nonfinite training loss')
            loss.backward()
            torch.nn.utils.clip_grad_norm_(params, 1.0, error_if_nonfinite=True)
            optimizer.step()
            schedule.step()
        model.save_pretrained(str(target), safe_serialization=True)
        # Force evaluation from the saved adapter, not the in-memory training state.
        self.active = self.model = None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ('base', 'incumbent', 'data', 'out', 'verifier'):
        parser.add_argument('--' + key, type=Path, required=True)
    args = parser.parse_args()
    data = {}
    for split in ('original', 'hard', 'mine', 'dev'):
        with (args.data / (split + '.jsonl')).open(encoding='utf-8') as f:
            data[split] = [json.loads(line) for line in f]
    validate(data)
    verifier = args.verifier.resolve(strict=True)

    def verify(task, answer):
        result = subprocess.run([str(verifier)], timeout=60, check=True,
                                input=json.dumps(dict(task_id=task, answer=answer)),
                                text=True, stdout=subprocess.PIPE)
        return json.loads(result.stdout)

    run(data, args.incumbent.resolve(strict=True), args.out.resolve(),
        AdapterModel(args.base.resolve(strict=True)), verify)


if __name__ == '__main__':
    main()
