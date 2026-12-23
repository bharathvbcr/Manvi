"""Download pinned official checkpoints, no remote Python. Run in experiments/q38."""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
from pathlib import Path
import shutil
import time
from urllib.request import urlopen

PINS = {'Qwen3.8-27B':'37561816e66b5b9153b1b64c10968c18c1e6f4a0',
        'Qwen3.8-27B-FP8':'c3a462cc3d38cf351f3b26cbd763469eeb74ef81'}


def fetch(name):
    rev=PINS[name]
    with urlopen(f'https://huggingface.co/api/models/Qwen/{name}/revision/{rev}?blobs=true',timeout=30) as f:
        meta=json.load(f)
    if meta['sha']!=rev or meta['cardData']['license']!='apache-2.0':
        raise ValueError('model metadata changed')
    dest=Path(name)
    dest.mkdir(exist_ok=True)
    files=[r for r in meta['siblings'] if r['rfilename'].endswith(('.safetensors','.json','.jinja','.txt')) or r['rfilename']=='LICENSE']
    if not 25*2**30<sum(r['size'] for r in files)<55*2**30:
        raise ValueError('unexpected model size')
    def one(row):
        filename=row['rfilename']
        if Path(filename).name!=filename:
            raise ValueError('unexpected path')
        out=dest/filename
        tmp=dest/(filename+'.part')
        size=row['size']
        def valid(path):
            if path.stat().st_size!=size:
                return False
            with path.open('rb') as f:
                if 'lfs' in row:
                    return hashlib.file_digest(f,'sha256').hexdigest()==row['lfs']['sha256']
                return hashlib.sha1(f'blob {size}\0'.encode()+f.read()).hexdigest()==row['blobId']
        if out.exists() and valid(out):
            return
        for attempt in range(4):
            try:
                with urlopen(f'https://huggingface.co/Qwen/{name}/resolve/{rev}/{filename}',timeout=100) as remote,tmp.open('wb') as f:
                    while chunk:=remote.read(4*1024*1024):
                        if f.tell()+len(chunk)>size:
                            raise ValueError('oversized response')
                        f.write(chunk)
                if not valid(tmp):
                    raise ValueError('checksum mismatch')
                tmp.replace(out)
                print(name,filename,size,flush=True)
                return
            except (OSError,ValueError) as exc:
                print(filename,attempt,type(exc).__name__,flush=True)
                time.sleep(2**attempt)
        raise RuntimeError('failed: '+filename)
    with ThreadPoolExecutor(4) as pool:
        list(pool.map(one,files))
    (dest/'verified.json').write_text(json.dumps(dict(revision=rev,files=files)))
    print('VERIFIED',name,flush=True)


if __name__=='__main__':
    if shutil.disk_usage('.').free<110*2**30:
        raise SystemExit('low disk')
    for model in PINS:
        fetch(model)
