"""One-GPU, offline, shadow-only benchmark. Run from experiments/q38."""
import json
import sys
import time
from contextlib import nullcontext
from pathlib import Path
import torch
from torch import nn
from safetensors import safe_open
from safetensors.torch import save_file,load_file
from transformers import AutoModelForCausalLM, AutoTokenizer, Qwen3_5ForCausalLM
from lappi_q38 import loop,specialists,route,CYCLE
from lappi_q38_fetch import PINS

ROOT=Path(__file__).resolve().parents[2]
sys.path.insert(0,str(ROOT))
from lappi_grounded import build
from lappi_witness import validate, augment
from lappi_rsi import save

BF,FP=map(Path,PINS)
KERNEL='061130fedf845f320c56de4425f7404f6512c87e'
OUT=Path('pilot')


class FrozenFP8(nn.Module):
    def __init__(self,w,scales,matmul):
        super().__init__()
        if w.dtype!=torch.float8_e4m3fn or tuple(scales.shape)!=tuple(d//128 for d in w.shape) or any(d%128 for d in w.shape):
            raise ValueError('unsupported FP8 block')
        self.register_buffer('weight',w)
        self.register_buffer('scale',scales.float())
        self.matmul=matmul

    def forward(self,x):
        if x.requires_grad:
            raise RuntimeError('no backward through FP8 prefix')
        return self.matmul(x.contiguous(),self.weight,self.scale,[128,128],x.dtype,activation_scale=None)


def quantize(model,limit):
    # Replace only indexed FP8 linears. Norms, embeddings, unquantized layers and head stay BF16.
    from kernels import get_kernel
    kernel=get_kernel('kernels-community/finegrained-fp8',revision=KERNEL)
    index=json.loads((FP/'model.safetensors.index.json').read_text())['weight_map']
    count=0
    for i,layer in enumerate(model.model.layers[:limit]):
        prefix=f'model.language_model.layers.{i}.'
        for key,shard in index.items():
            if not key.startswith(prefix) or not key.endswith('.weight_scale_inv'):
                continue
            sub=key[len(prefix):].removesuffix('.weight_scale_inv')
            parent,field=sub.rsplit('.',1)
            block=layer.get_submodule(parent)
            orig=getattr(block,field)
            if Path(shard).name!=shard or type(orig) is not nn.Linear or orig.bias is not None:
                raise ValueError(key)
            with safe_open(FP/shard,framework='pt') as f:
                weights=f.get_tensor(prefix+sub+'.weight')
                if weights.shape!=orig.weight.shape:
                    raise ValueError('shape mismatch')
                setattr(block,field,FrozenFP8(weights,f.get_tensor(key),kernel.matmul))
            count+=1
    if count!=limit//4*25:
        raise ValueError('missing FP8 projections')
    print('FP8 projections',count,flush=True)


def load(kind):
    path='Qwen/Qwen3-8B' if kind=='8b' else BF
    if kind!='8b':
        for folder in (BF,FP):
            if json.loads((folder/'verified.json').read_text())['revision']!=PINS[folder.name]:
                raise ValueError('model revision mismatch')
    tok=AutoTokenizer.from_pretrained(path,local_files_only=True,padding_side='left')
    cls=AutoModelForCausalLM if kind=='8b' else Qwen3_5ForCausalLM
    model,info=cls.from_pretrained(path,local_files_only=True,dtype=torch.bfloat16,device_map={'':'cpu'},
                                  attn_implementation='sdpa',output_loading_info=True)
    if any(info.get(key) for key in ('missing_keys','unexpected_keys','mismatched_keys','error_msgs')):
        raise ValueError('weight mapping failed')
    model.requires_grad_(False).eval()
    if kind!='8b' and list(model.config.layer_types)!=CYCLE*16:
        raise ValueError('unexpected hybrid layout')
    if kind in ('fp8','mixed'):
        quantize(model,64 if kind=='fp8' else 56)
    return model,tok


def tasks(train=False):
    rows=build('train',32) if train else [r for r in build('challenge',44) if int(r['group'].split(':')[-1])>=28]
    validate(rows)
    return rows


def prompt(tok,r,role,reverse,assisted=False):
    body=r['prompt'].split('DevCouncil PRGate:',1)[1].removesuffix('JSON:\n')
    if assisted:
        body=augment(body)
    if role==0:
        question='For this input only, did the caller return value change? Checks cover other inputs.'
    else:
        question='Policy: require a specialist if sensitive_paths is positive OR affected_tests_run is failed. Is review required?'
    choices='A: No. B: Yes.' if reverse else 'A: Yes. B: No.'
    text='DevCouncil PRGate:'+body+'\n'+question+' '+choices+' Answer with one letter.'
    return tok.apply_chat_template([dict(role='user',content=text)],tokenize=False,add_generation_prompt=True,enable_thinking=False)+'Answer:'


def compute(model,tok,rows,roles,reverse,mods,assist=False):
    texts=[prompt(tok,r,i,rev,assist) for r,i,rev in zip(rows,roles,reverse,strict=True)]
    ids=tok(texts,padding=True,add_special_tokens=False,return_tensors='pt').to('cuda')
    if ids.input_ids.shape[1]>512:
        raise ValueError('token budget exceeded')
    if mods:
        route(mods,torch.tensor(roles,device='cuda'))
    letters=[tok.encode(s,add_special_tokens=False) for s in (' A',' B')]
    if any(len(v)!=1 for v in letters) or letters[0]==letters[1]:
        raise ValueError('invalid token pair')
    scores=model(**ids,use_cache=False,logits_to_keep=1).logits[:,-1,[v[0] for v in letters]].float()
    if not torch.isfinite(scores).all():
        raise FloatingPointError('nonfinite logits')
    return (scores[:,0]-scores[:,1])*torch.tensor([(-1 if rev else 1) for rev in reverse],device='cuda')


def target(r,role):
    y=json.loads(r['answer'])
    return y['decision']=='regression' if not role else y['security_review'] or y['checks']=='failed'


@torch.no_grad()
def evaluate(model,tok,mods=None,assist=False):
    rows=tasks()
    model.eval()
    outputs={}
    for role in (0,1):
        start=time.monotonic()
        logits=[]
        for i in range(0,len(rows),2):
            batch=rows[i:i+2]
            logits.append(compute(model,tok,batch*2,[role]*4,[False,False,True,True],mods,assist).view(2,2).cpu())
        z=torch.cat(logits,dim=1)
        y=torch.tensor([target(r,role) for r in rows])
        if not y.any() or y.all():
            raise ValueError('missing class')
        pred=z.mean(0)>0
        recall=pred[y].float().mean().item()
        specificity=(~pred[~y]).float().mean().item()
        outputs[['engineering','policy'][role]]=dict(n=len(y),positive=int(y.sum()),recall=recall,
            specificity=specificity,balanced=(recall+specificity)/2,flip=float(((z[0]>0)!=(z[1]>0)).float().mean()),
            seconds=time.monotonic()-start)
    return outputs


def dual(model,tok):
    mods=specialists(model)
    params=[p for p in model.parameters() if p.requires_grad]
    opt=torch.optim.AdamW(params,lr=1e-4,weight_decay=0.)
    rows=tasks(True)
    model.train()
    for step in range(96):
        pair=rows[2*step:2*step+2]
        roles=[0,0,1,1]
        rev=[False,True,True,False]
        y=torch.tensor([target(r,i) for r,i in zip(pair*2,roles)],device='cuda',dtype=torch.float32)
        opt.zero_grad(set_to_none=True)
        logits=compute(model,tok,pair*2,roles,rev,mods)
        loss=nn.functional.binary_cross_entropy_with_logits(logits,y)
        loss.backward()
        nn.utils.clip_grad_norm_(params,1.,error_if_nonfinite=True)
        opt.step()
        if step%16==0:
            print('dual',step,float(loss.detach()),flush=True)
    tensors={name:p.detach().cpu() for name,p in model.named_parameters() if p.requires_grad}
    if not all(any(t[i].abs().max()>0 for name,t in tensors.items() if name.endswith('.b')) for i in range(2)):
        raise ValueError('inactive specialist')
    path=OUT/'dual.safetensors'
    save_file(tensors,path)
    for key,value in load_file(path).items():
        torch.testing.assert_close(value,tensors[key],atol=0,rtol=0)
    return dict(params=sum(p.numel() for p in params),scores=evaluate(model,tok,mods))


def run(kind):
    torch.manual_seed(72)
    model,tok=load(kind)
    model.cuda()
    print(kind,'loaded GiB',torch.cuda.memory_allocated()/2**30,flush=True)
    with torch.no_grad():
        compute(model,tok,tasks()[:1],[0],[False],None)
    if kind=='mixed':
        control=evaluate(model,tok)
        save(OUT/'mixed_control.json',control)
        result=dual(model,tok)
        result['control']=control
    else:
        result={}
        for mode in (['plain','early','half','late','residual','assisted'] if kind=='bf16' else ['plain','assisted']):
            start={'early':20,'late':36}.get(mode,28)
            scope=nullcontext() if mode in ('plain','assisted') else loop(model,start,'residual' if mode=='residual' else 'half')
            with scope:
                result[mode]=evaluate(model,tok,assist=mode=='assisted')
            save(OUT/f'{kind}_{mode}.json',result[mode])
            print(kind,mode,result[mode],flush=True)
    result['peak_gib']=torch.cuda.max_memory_allocated()/2**30
    save(OUT/f'{kind}.json',result)


if __name__=='__main__':
    kind,=sys.argv[1:]
    if kind not in ('8b','bf16','fp8','mixed'):
        raise ValueError(kind)
    run(kind)
