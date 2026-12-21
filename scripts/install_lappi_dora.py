"""Install in lappi-pr-data after check_lappi_dora.py. Running Python workers retain their loaded code."""
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

root = Path('gpu/scripts')
target = root / 'train_dpo_hard_errors.py'
direction = Path('lappi_direction.py')
updated = Path('lappi_direction_staged.py')
pins = {target: '09683d58ec18c694a937dc29982a6b79de5ca4a12e3c5d2ded43a01c06d8131a',
        direction: 'f9217c5dfd4038c47acacae103b7aef9705db2ab7bef23410f7eb312f5e9642e',
        updated: '138d13ea7fb403e3d842543a1f9640d2e65e1c657361532fc95bde79552311b7',
        root/'lappi_dora_cache.py': '7aca51aa8a724d7a7156ac0ddda06d6260112cf6bb41c3f07eda37ea99034f22'}


def verify():
    for path, expected in pins.items():
        if hashlib.sha256(path.read_bytes()).hexdigest() != expected:
            raise RuntimeError(path)


verify()
with tempfile.TemporaryDirectory(dir=root) as tmp:
    stage = Path(tmp)/target.name
    marker = '    n_sft_per_epoch = int('
    stage.write_text(target.read_text().replace(marker, '''    from lappi_dora_cache import install
    print("[efficiency] DoRA cached layers:", install(model, optimizer), flush=True)

''' + marker))
    pins[stage] = '6f7f7fcdec34cb64a61e5728cad487d58beec4692d69b15af2c4aaea11a23558'
    verify()
    shutil.copymode(target, stage)
    (stage.parent/'lappi_dora_cache.py').hardlink_to(root/'lappi_dora_cache.py')
    env = dict(os.environ, CUDA_VISIBLE_DEVICES='', HF_HUB_OFFLINE='1', USE_TF='0', OMP_NUM_THREADS='2',
               PYTHONDONTWRITEBYTECODE='1', PYTHONPATH=os.pathsep.join([str(stage.parent.resolve()),str(root.resolve())]))
    subprocess.run([sys.executable,'-m','unittest','check_lappi_v36','test_rsi_pipeline'],env=env,timeout=90,check=True)
    subprocess.run([sys.executable,'-c', '''import lappi_direction_staged as d,sys
from pathlib import Path
d.NATIVE=Path(sys.argv[1]);sys.argv=[str(d.NATIVE),*d.TRAIN[3:],'--dry-run'];d.train()''',str(stage)],
                   env=env,timeout=60,check=True)
    verify()
    for old in (direction,target):
        old.with_suffix('.precache.bak').hardlink_to(old)
    updated.replace(direction)
    stage.replace(target)
    print('Installed for future trainer processes')
