"""Install only against the audited native v3.4 launcher before the watcher starts it."""
import hashlib
from pathlib import Path
import shutil
import subprocess

loop = Path('gpu/scripts/run_rsi_loop.sh')
original = loop.read_bytes()
if hashlib.sha256(original).hexdigest() != '655b93a66f8f03820542cf3f26ef3094bfcd9da3ab12087b378b1e0222a848b8':
    raise SystemExit('unexpected native version')
backup = loop.with_suffix('.v34.bak')
if backup.exists() or Path('rsi_watch/started').exists():
    raise SystemExit('already installed or started')
for name in ('lappi_rank_v35.py', 'lappi_hunk_v35.py'):
    if not loop.with_name(name).is_file():
        raise SystemExit('missing ' + name)
src = original.decode().replace('rsi_mine_and_gate.py gate', 'lappi_rank_v35.py gate')
for label in ('Arm A', 'Arm B', 'Round-2'):
    marker = f'else\n  echo "[rsi-loop] {label} REJECTED'
    if src.count(marker) != 1:
        raise SystemExit('unexpected gate branch')
    src = src.replace(marker, 'else\n  rc=$?\n  if [[ $rc != 2 ]]; then echo "Gate failed ($rc), aborting" >&2; exit "$rc"; fi\n  echo "[rsi-loop] ' + label + ' REJECTED')
# A normal rejection of both ranking arms should not suppress independent head refinement.
run = '''run_hunk_review() {
  echo "[v3.5] Frozen-backbone hunk review"
  local busy
  busy="$(timeout 15 nvidia-smi --query-compute-apps=pid --format=csv,noheader)" || return 1
  if [[ -n "$busy" ]]; then echo "GPU busy, not starting head review" >&2; return 1; fi
  HF_HUB_OFFLINE=1 timeout -k 60s 3h python3 gpu/scripts/lappi_hunk_v35.py --run
}
'''
src = src.replace('set -euo pipefail', 'set -euo pipefail\n' + run)
src = src.replace('  exit 0\n', '  run_hunk_review\n  exit 0\n').replace('echo "RSI Done!"', 'run_hunk_review\necho "RSI Done!"')
if src.count('run_hunk_review\n') != 2 or src.count('lappi_rank_v35.py gate') != 3:
    raise SystemExit('unexpected launcher layout')
subprocess.run(['bash', '-n'], input=src, text=True, timeout=10, check=True)
staged = loop.with_suffix('.v35.tmp')
with staged.open('x') as stream:
    stream.write(src)
shutil.copymode(loop, staged)
if loop.read_bytes() != original or Path('rsi_watch/started').exists():
    raise SystemExit('launcher changed or started')
backup.hardlink_to(loop)
staged.replace(loop)
print('Installed; rollback copy:', backup)
