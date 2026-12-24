"""Weight-tied middle-block recurrence for full-sequence Qwen3 PR scoring."""
import json
from pathlib import Path

import torch

SPEC = dict(schema='lappi.looped-qwen3.v1', layers=36, start=16, stop=20, passes=2, residual=.125)
MANIFEST = 'looped.json'


def install(model, spec=None):
    """Install after fitting the unlooped reference. Never register duplicate PEFT weights."""
    spec = dict(SPEC if spec is None else spec)
    base = model.get_base_model() if hasattr(model, 'get_base_model') else model
    decoder = base.model
    layers = decoder.layers
    start, stop = spec['start'], spec['stop']
    if (base.config.model_type != 'qwen3' or spec['schema'] != SPEC['schema'] or
            spec['layers'] != len(layers) or len(layers) != base.config.num_hidden_layers or
            not 0 <= start < stop < len(layers) or spec['passes'] != 2 or
            not 0 < spec['residual'] <= 1 or hasattr(decoder, '_lappi_loop')):
        raise ValueError('unsupported or already looped decoder')
    block = tuple(layers[i] for i in range(start, stop))
    if any(layer.attention_type != 'full_attention' for layer in (*block,layers[stop])):
        raise ValueError('recurrence needs a uniform full-attention mask')

    def no_cache(module, args, kwargs):
        if len(args)>3 or kwargs.get('use_cache') or kwargs.get('past_key_values') is not None:
            raise ValueError('looped scoring requires a full sequence, not KV caching')
        kwargs['use_cache'] = False
        return args, kwargs

    def repeat(module, args, kwargs):
        if len(args)!=1 or kwargs.get('past_key_values') is not None or kwargs.get('use_cache'):
            raise ValueError('unexpected decoder invocation')
        # At entry to layer stop the first pass has already finished. Reuse
        # the same mask, position embeddings, adapters and checkpoint policy.
        first, = args
        state = first
        for layer in block:
            state = layer(state, **kwargs)
        return (torch.lerp(first, state, spec['residual']),), kwargs

    base.config.use_cache = False
    decoder.register_forward_pre_hook(no_cache, with_kwargs=True)
    layers[stop].register_forward_pre_hook(repeat, with_kwargs=True)
    decoder._lappi_loop = spec
    return model


def save_spec(model, folder):
    spec = model.get_base_model().model._lappi_loop
    if spec != SPEC:
        raise ValueError('not the production experiment architecture')
    (Path(folder)/MANIFEST).write_text(json.dumps(spec, sort_keys=True)+'\n')


def load_looped(base, folder, is_trainable=False):
    from lappi_scoring import load_peft_with_chain
    spec = json.loads((Path(folder)/MANIFEST).read_text())
    if spec != SPEC:
        raise ValueError('unexpected loop architecture')
    model, chain = load_peft_with_chain(base, Path(folder), is_trainable=is_trainable)
    return install(model,spec), chain
