"""Run python3 shell.py TAG1 TAG2 for the cost of make build in new containers."""
import statistics, subprocess, sys, time
out = {tag:[] for tag in sys.argv[1:]}
for i in range(5):
    for tag in out:
        start=time.monotonic()
        result=subprocess.check_output(['docker','run','--rm','--cpus','2','-e','GOMAXPROCS=2','-e','GOFLAGS=-p=2',tag,'sh','-ec','rm bin/database; make build >/dev/null; sha256sum bin/database'],text=True)
        elapsed=round(time.monotonic()-start,3)
        assert result.split()[0]=='fad53817ab27f14d1e1c3731aa9dc3272c10ec8ba00ba267cb6b26946d982724'
        print(tag,i+1,elapsed,'hash matched',flush=True)
        out[tag].append(elapsed)
for tag,times in out.items():
    print(tag,'seconds median',statistics.median(times),'range',min(times),max(times))
print('verified',sum(map(len,out.values())),'errors 0')
