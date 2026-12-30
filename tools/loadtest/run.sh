#!/bin/bash
# irta.service と同じ制限をかけた使い捨てのサーバーを手元で動かし、メモリとCPUを測る。
# 本番のサーバーでは実行しない。文書の数は DOCS、CPUの上限は CPU で変えられる。
set -euo pipefail
cd "$(dirname "$0")/../.."
go=${GO:-go} docs=${DOCS:-1000} cpu=${CPU:-50%} port=${PORT:-18091}
dir=$PWD/dev-data/load-$docs
unit=irta-load-$port
mkdir -p "$dir"
printf '[site]\nbase_url = "http://localhost:%s"\n[server]\nlisten = "127.0.0.1:%s"\n[storage]\ndata_dir = "%s"\nmin_free_mb = 100\n' "$port" "$port" "$dir/data" > "$dir/config.toml"
"$go" build -o bin/loadtest ./tools/loadtest
if [ ! -d "$dir/data" ]; then
    ./bin/irta seed -config "$dir/config.toml"
    ./bin/loadtest fill -config "$dir/config.toml" -n "$docs"
fi
systemd-run --user --quiet --collect --unit="$unit" -p Type=notify -p MemoryHigh=48M -p MemoryMax=64M -p CPUQuota="$cpu" \
    -p CPUAffinity=0-1 "$PWD/bin/irta" serve -config "$dir/config.toml"
trap 'systemctl --user stop "$unit"' EXIT
pid=$(systemctl --user show "$unit" -p MainPID --value)
echo "文書 $docs 件、CPU上限 $cpu"
./bin/loadtest run -base "http://localhost:$port" -pid "$pid" "$@"
echo "強制終了（oom_kill）の回数: $(awk '$1=="oom_kill"{print $2}' "/sys/fs/cgroup$(cut -d: -f3 "/proc/$pid/cgroup")/memory.events")"
