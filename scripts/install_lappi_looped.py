"""Stage an isolated looped variant of the audited native trainer on the training host."""
import hashlib
from pathlib import Path


def stage():
    root = Path('gpu/scripts')
    source = root/'train_dpo_hard_errors.py'
    target = root/'train_lappi_looped.py'
    raw = source.read_bytes()
    if hashlib.sha256(raw).hexdigest() != '6f7f7fcdec34cb64a61e5728cad487d58beec4692d69b15af2c4aaea11a23558':
        raise ValueError('review new trainer before staging')
    text = raw.decode()
    edits = [
        ('    load_peft_with_chain,\n',''),
        ('    # Separate weight_decay', '''    # Reference scores must use the original nonrecurrent SFT model.
    import lappi_looped
    lappi_looped.install(model)
    print('[architecture]', lappi_looped.SPEC, flush=True)
    # Separate weight_decay'''),
        ('            model.save_pretrained(out_adapter)', '''            model.save_pretrained(out_adapter)
            lappi_looped.save_spec(model, out_adapter)'''),
        ('load_peft_with_chain(reloaded_base, out_adapter, is_trainable=False)',
         'lappi_looped.load_looped(reloaded_base, out_adapter, is_trainable=False)'),
        ('        "trainer_revision": "v3.6",', '''        "trainer_revision": "v3.6-looped1",
        "architecture": lappi_looped.SPEC,''')]
    for old,new in edits:
        if text.count(old)!=1:
            raise ValueError(old)
        text = text.replace(old,new)
    compile(text,str(target),'exec')
    with target.open('x') as f:
        f.write(text)
    print('Staged',target,hashlib.sha256(target.read_bytes()).hexdigest())


if __name__=='__main__':
    stage()
