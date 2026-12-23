"""Qwen3.8 hybrid full-sequence depth and shared-base adapter experiments."""
from contextlib import contextmanager
import torch
from torch import nn

CYCLE = ['linear_attention']*3+['full_attention']


@contextmanager
def loop(model, start=28, method='half'):
    """Repeat one aligned cycle; each layer retains its own mask and RoPE arguments.

    Only use for synchronous scoring, never generation or checkpointed training.
    """
    decoder=model.model
    layers=decoder.layers
    if (method not in ('half','residual') or type(start)!=int or start<0 or start%4 or start+4>=len(layers)
            or model.training or decoder.config.model_type!='qwen3_5_text' or hasattr(decoder,'_lappi_cycle')):
        raise ValueError('invalid hybrid depth experiment')
    block=tuple(layers[start:start+4])
    if [layer.layer_type for layer in block]!=CYCLE:
        raise ValueError('expected three DeltaNet and one full-attention layer')
    state={}
    hooks=[]
    decoder._lappi_cycle=True

    def begin(module,args,kwargs):
        state.clear()
        if (torch.is_grad_enabled() or module.training or len(args)>3 or kwargs.get('past_key_values') is not None
                or kwargs.get('use_cache') is not False):
            raise ValueError('use no_grad and explicitly disable caching')

    def remember(layer,args,kwargs):
        if state.get('running'):
            return
        if len(args)!=1 or kwargs.get('past_key_values') is not None or kwargs.get('use_cache'):
            raise ValueError('cannot share a layer cache across cycles')
        if layer is block[0]:
            state['input']=args[0]
        state[layer]=kwargs.copy()

    def repeat(layer,args,kwargs):
        if len(args)!=1 or state.get('running'):
            raise ValueError('invalid cycle boundary')
        state['running']=True
        first=args[0]
        anchor=torch.lerp(state['input'],first,.5) if method=='half' else first
        x=anchor
        for shared in block:
            x=shared(x,**state[shared])
        state.clear()
        return (torch.lerp(anchor,x,.5 if method=='half' else .125),),kwargs

    try:
        hooks.append(decoder.register_forward_pre_hook(begin,with_kwargs=True))
        for layer in block:
            hooks.append(layer.register_forward_pre_hook(remember,with_kwargs=True))
        hooks.append(layers[start+4].register_forward_pre_hook(repeat,with_kwargs=True))
        yield model
    finally:
        for hook in hooks:
            hook.remove()
        state.clear()
        del decoder._lappi_cycle


class DualLoRA(nn.Module):
    """Frozen linear + per-row LoRA. No global adapter switching or base replication."""
    def __init__(self, base, rank=8):
        super().__init__()
        if type(base) is not nn.Linear or base.bias is not None:
            raise ValueError('BF16 or FP32 bias-free projections only')
        self.base=base.requires_grad_(False)
        self.a=nn.Parameter(torch.empty(2,rank,base.in_features,device=base.weight.device))
        self.b=nn.Parameter(torch.zeros(2,base.out_features,rank,device=base.weight.device))
        nn.init.normal_(self.a,std=base.in_features**-.5)
        self.route=None

    def forward(self,x):
        ids=self.route
        if ids is None or x.ndim!=3 or ids.shape!=(len(x),):
            raise ValueError('one route per sequence required')
        a,b=self.a.index_select(0,ids),self.b.index_select(0,ids)
        residual=torch.bmm(torch.bmm(x.float(),a.transpose(1,2)),b.transpose(1,2))
        return self.base(x)+residual.to(x.dtype)*2


def specialists(model,last=8):
    if not 0<last<=len(model.model.layers) or last%4:
        raise ValueError('use whole hybrid cycles')
    targets=[]
    for layer in model.model.layers[-last:]:
        if layer.layer_type=='full_attention':
            targets.extend([(layer.self_attn,'q_proj'),(layer.self_attn,'v_proj')])
        elif layer.layer_type=='linear_attention':
            targets.append((layer.linear_attn,'out_proj'))
        else:
            raise ValueError('unsupported mixer')
        targets.append((layer.mlp,'down_proj'))
    model.requires_grad_(False)
    modules=[DualLoRA(getattr(m,k)) for m,k in targets]
    for (parent,name),module in zip(targets,modules,strict=True):
        setattr(parent,name,module)
    return modules


def route(modules,ids):
    if ids.ndim!=1 or ids.dtype!=torch.long or not ((ids==0)|(ids==1)).all():
        raise ValueError('invalid scope')
    for m in modules:
        m.route=ids
