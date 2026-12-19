"""Run python3 bench.py LEFT_DIR RIGHT_DIR. Both must be clean source exports with distinct, short directory names. Uses temporary Docker tags."""
import json, os, statistics, subprocess, sys, tempfile, time, shutil, uuid
from pathlib import Path

sides = [Path(p).resolve() for p in sys.argv[1:]]
assert len(sides) == 2 and sides[0].name != sides[1].name
run = uuid.uuid4().hex[:8]
rows = {p.name: [] for p in sides}
errors = work = 0
def docker(*args):
    return subprocess.check_output(['docker', *args], text=True).strip()
with tempfile.TemporaryDirectory() as scratch:
    for side in sides:
        shutil.copytree(side, Path(scratch)/side.name, symlinks=True, ignore=shutil.ignore_patterns('.git'))
    for sample in range(1,6):
        marker = run + str(sample)
        for side in sides:
            folder = Path(scratch)/side.name
            src = Path('internal/buildinfo/buildinfo.go')
            before = (side/src).read_text()
            assert before.count('BuildIdentity,') == 1
            (folder/src).write_text(before.replace('BuildIdentity,', 'BuildIdentity + "-'+marker+'",'))
            tag = 'db-bench-'+run+':'+side.name
            try:
                start = time.monotonic()
                subprocess.run(['docker','build','--progress=plain','-t',tag,'-f','dev.Dockerfile','.'],cwd=folder,check=True,stdout=sys.stderr)
                version = json.loads(docker('run','--rm',tag,'bin/database','version','--format=json'))
                elapsed = time.monotonic() - start
                assert version['build_identity'] == 'local-'+marker and version['platform'].startswith('linux/')
                size = int(docker('image','inspect','-f','{{.Size}}',tag))
                work += 1
                rows[side.name].append((size, round(elapsed,3)))
                print(side.name, sample, marker, size, round(elapsed,3), flush=True)
            except Exception:
                errors += 1
                raise
            finally:
                print('builds_verified',work,'errors',errors,flush=True)
                subprocess.run(['docker','image','rm',tag],stdout=subprocess.DEVNULL,check=False)
for side, samples in rows.items():
    for unit, values in zip(('bytes','seconds'),zip(*samples)):
        print(side,unit,'median',statistics.median(values),'range',min(values),max(values))
