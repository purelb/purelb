#!/usr/bin/env bash
# Copyright 2026 Acnodal Inc.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# The egress eBPF stage's load and soak tests, each kernel in a throwaway VM,
# one at a time for the load part (its CPU numbers are relative: compare within
# a kernel) and in parallel for the soak (it only reads the VM's own slab).
# gate is the whole performance gate (Verification 4), one kernel at a time:
# the address guard's own per-packet cost first, which the absolute BPF
# budgets are scaled by (they were set on a VM where it was 17 ns IPv4, 23 ns
# IPv6), then every gate measurement; a table of each kernel's results ends it.
# cpu runs the gate's per-packet measurements once per host CPU set, the VM
# pinned to it, and compares them: how much the processor moves the numbers.
#
#   hack/bpf-vm/stage-perf.sh load|soak|gate|cpu
#
#   BPF_VM_KERNELS  the kernels. The soak's default has 6.6.159 for 6.6.15, which
#                   leaks on the tunnel path by CVE-2025-40183 (egress requires it
#                   fixed); the load test keeps the kernel floor.
#   BPF_VM_LOGS     where each kernel's console log is kept
#   STAGE_SOAK      how long the soak watches each path (default 10m)
#   GATE_CPUSETS    cpu: the host CPU lists to compare (taskset -c syntax), space
#                   separated, e.g. one per kind of core or one per socket
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
HERE=hack/bpf-vm
PART=${1:?usage: stage-perf.sh load|soak|gate|cpu}
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
LOGS=${BPF_VM_LOGS:-$(mktemp -d -t purelb-stage-perf.XXXXXX)}
mkdir -p "$LOGS" "$W/files"
CGO_ENABLED=0 go build -o "$W/vminit" ./$HERE/vminit
CGO_ENABLED=0 go test -c -o "$W/files/datapath.test" ./internal/egress/datapath/
if [ "$PART" = gate ] || [ "$PART" = cpu ]; then
	CGO_ENABLED=0 go test -c -o "$W/files/addrguard.test" ./internal/addrguard/
	CGO_ENABLED=0 go test -c -o "$W/files/agent.test" ./internal/egress/agent/
fi

case $PART in
load)
	KERNELS=${BPF_VM_KERNELS:-debian-6.6.15 ubuntu-6.8.0-146-generic debian-6.12.111 ubuntu-6.17.0-1022-azure debian-6.18.12-bpo}
	cat >"$W/cmds" <<-CMDS
		bpf,net_admin /t/datapath.test -test.v -test.run ^TestPodReplyCost\$
		bpf,net_admin,sys_admin,net_raw /t/datapath.test -test.v -test.run ^TestPerfEBPFStageLoad\$ -egress-perf
	CMDS
	;;
soak)
	KERNELS=${BPF_VM_KERNELS:-mainline-6.6.159 ubuntu-6.8.0-146-generic debian-6.12.111 ubuntu-6.17.0-1022-azure debian-6.18.12-bpo}
	cat >"$W/cmds" <<-CMDS
		bpf,net_admin,sys_admin,net_raw /t/datapath.test -test.v -test.run ^TestPerfEBPFStageSoak\$ -egress-perf -egress-soak ${STAGE_SOAK:-10m}
	CMDS
	;;
gate)
	# Egress requires CVE-2025-40183 fixed, so 6.6 is 6.6.159.
	KERNELS=${BPF_VM_KERNELS:-mainline-6.6.159 ubuntu-6.8.0-146-generic debian-6.12.111 ubuntu-6.17.0-1022-azure debian-6.18.12-bpo}
	# 4,096 pod namespaces for the restart test.
	export BPF_VM_MEM=${BPF_VM_MEM:-4G}
	cat >"$W/cmds" <<-CMDS
		bpf,net_admin /t/addrguard.test -test.v -test.run ^TestBPFNonVIPBudget\$
		bpf,net_admin /t/datapath.test -test.v -test.run ^(TestGateBPF|TestGateBPFCache|TestGateNatFillEBPF|TestGateMapMemory|TestEBPFStageCost)\$ -egress-perf
		bpf,net_admin,sys_admin,net_raw /t/datapath.test -test.v -test.run ^(TestGateTunnel|TestGateNft|TestGateNatFillNft|TestGateConntrack|TestPerfEBPFStageLoad)\$ -egress-perf
		bpf,net_admin,sys_admin,net_raw /t/agent.test -test.v -test.run ^TestPerfRestartConvergence\$ -egress-perf
	CMDS
	;;
cpu)
	: "${GATE_CPUSETS:?cpu: set GATE_CPUSETS to the host CPU lists to compare}"
	KERNELS=${BPF_VM_KERNELS:-mainline-6.6.159 ubuntu-6.8.0-146-generic debian-6.12.111 ubuntu-6.17.0-1022-azure debian-6.18.12-bpo}
	cat >"$W/cmds" <<-CMDS
		bpf,net_admin /t/addrguard.test -test.v -test.run ^TestBPFNonVIPBudget\$
		bpf,net_admin /t/datapath.test -test.v -test.run ^(TestGateBPF|TestGateBPFCache|TestEBPFStageCost)\$ -egress-perf
		bpf,net_admin,sys_admin,net_raw /t/datapath.test -test.v -test.run ^TestPerfEBPFStageLoad\$ -egress-perf
	CMDS
	;;
*)
	echo "stage-perf.sh: load, soak, gate or cpu, not $PART" >&2
	exit 2
	;;
esac

# gate_summary prints one kernel's GATE lines, with the absolute BPF budgets
# scaled by the guard measured in the same VM (reference: tcx 17 ns IPv4,
# 23 ns IPv6) and judged; the ratio budgets are asserted by the tests
# themselves, whose failures it lists.
gate_summary() {
	local k=$1 log=$2 g4 g6
	guard() { sed -nE "s/.*tcx $1 non-VIP: ([0-9.]+)(ns|µs)\/packet.*/\1 \2/p" "$log" | head -1 |
		awk '{ print ($2 == "µs") ? $1 * 1000 : $1 }'; }
	g4=$(guard ipv4)
	g6=$(guard ipv6)
	echo "=== $k (guard tcx: IPv4 ${g4:-?} ns, IPv6 ${g6:-?} ns)"
	if [ -z "$g4" ] || [ -z "$g6" ]; then
		echo "    no guard measurement: the BPF budgets can't be judged"
		return 1
	fi
	sed -nE 's/.*GATE ([^ ]+) ([^ ]+) (.*)$/\1 \2 \3/p' "$log" | awk -v g4="$g4" -v g6="$g6" '
		function budget(key) {
			if (key == "announce_miss_v4") return 2.6 * g4
			if (key == "announce_miss_v6") return 2.0 * g6
			if (key ~ /^announce_owner_local_v4/) return 60 * g4 / 17
			if (key ~ /^announce_owner_local_v6/) return 60 * g6 / 23
			if (key ~ /^announce_to_tunnel_v4/) return 85 * g4 / 17
			if (key ~ /^announce_to_tunnel_v6/) return 85 * g6 / 23
			if (key ~ /^announce_first_fragment_v4/) return 175 * g4 / 17
			if (key ~ /^announce_first_fragment_v6/) return 175 * g6 / 23
			if (key ~ /^pod_tag_/) return 1.5 * g4
			if (key == "stage_new_flow") return 600 * g4 / 17
			if (key == "stage_small_packet_IPv4") return 550 * g4 / 17
			if (key == "stage_small_packet_IPv6") return 550 * g6 / 23
			return -1
		}
		{
			b = budget($1)
			if (b < 0) { printf "    %-48s %10s %s\n", $1, $2, $3; next }
			v = ($2 + 0 <= b) ? "pass" : "FAIL"
			if (v == "FAIL") bad = 1
			printf "    %-48s %10s %s  (budget %.4g)  %s\n", $1, $2, $3, b, v
		}
		END { exit bad }'
	local rc=$?
	grep -E '^\s*--- FAIL' "$log" | sed 's/^ */    /' && rc=1
	return $rc
}

one() {
	local k=$1 kdir log
	kdir=$(BPF_VM_MODULES=egress $HERE/kernels.sh "$k")
	log="$LOGS/$PART-$k.log"
	if BPF_VM_TIMEOUT=${BPF_VM_TIMEOUT:-3600} $HERE/run.sh "$kdir" "$W/vminit" "$W/files" "$W/cmds" >"$log" 2>&1; then
		echo "PASS $k"
	else
		echo "FAIL $k (full console: $log)"
		return 1
	fi
}

# cpus lists the CPUs of a taskset list (0-3,8 -> 0 1 2 3 8).
cpus() {
	local r
	for r in ${1//,/ }; do
		if [[ $r == *-* ]]; then seq "${r%-*}" "${r#*-}"; else echo "$r"; fi
	done
}

# pinned runs kernel $1 on host CPU set $2 (set number $3) and records the
# processor: its model and the clock its CPUs ran at, sampled every second.
pinned() {
	local k=$1 set=$2 n=$3 kdir log first rc=0
	kdir=$(BPF_VM_MODULES=egress $HERE/kernels.sh "$k")
	log="$LOGS/cpu-$k-set$n.log"
	first=$(cpus "$set" | head -1)
	{
		echo "CPUSET $n: $set"
		awk -v c="$first" -F': ' '$1 ~ /^processor/ { p = $2 } p == c && $1 ~ /^model name/ { print "CPUMODEL " $2; exit }' /proc/cpuinfo
		f=/sys/devices/system/cpu/cpu$first/cpufreq/cpuinfo_max_freq
		[ -r "$f" ] && echo "CPUMAXMHZ $(($(cat "$f") / 1000))"
	} >"$log"
	(
		while :; do
			for c in $(cpus "$set"); do
				f=/sys/devices/system/cpu/cpu$c/cpufreq/scaling_cur_freq
				[ -r "$f" ] && echo $(($(cat "$f") / 1000))
			done
			sleep 1
		done
	) >"$W/mhz-$n" &
	local sampler=$!
	BPF_VM_TIMEOUT=${BPF_VM_TIMEOUT:-3600} taskset -c "$set" $HERE/run.sh "$kdir" "$W/vminit" "$W/files" "$W/cmds" >>"$log" 2>&1 || rc=1
	kill "$sampler"
	wait "$sampler" || true
	sort -n "$W/mhz-$n" | awk '{ v[NR] = $1 } END { if (NR) print "CPUMHZ " v[int((NR + 1) / 2)] " MHz (median of " NR " samples)"; else print "CPUMHZ unknown (no cpufreq)" }' >>"$log"
	if [ $rc = 0 ]; then echo "PASS $k set $n ($set)"; else echo "FAIL $k set $n ($set) (full console: $log)"; fi
	return $rc
}

# cpu_summary prints, for kernel $1, each set's processor and every GATE line
# side by side, with each set's value over the first set's.
cpu_summary() {
	local k=$1 n=0 set logs=()
	echo "=== $k"
	for set in $GATE_CPUSETS; do
		n=$((n + 1))
		logs+=("$LOGS/cpu-$k-set$n.log")
		echo "    set $n ($set): $(sed -n 's/^CPUMODEL //p' "$LOGS/cpu-$k-set$n.log"), max $(sed -n 's/^CPUMAXMHZ //p' "$LOGS/cpu-$k-set$n.log") MHz, ran at $(sed -n 's/^CPUMHZ //p' "$LOGS/cpu-$k-set$n.log")"
	done
	awk '
		FNR == 1 { f++ }
		/GATE [^ ]+ [^ ]+ / { sub(/.*GATE /, ""); k = $1; if (!(k in seen)) { seen[k] = 1; order[++n] = k }; v[k, f] = $2; u[k] = $3 }
		END {
			for (i = 1; i <= n; i++) {
				k = order[i]; line = sprintf("    %-44s", k)
				for (j = 1; j <= f; j++) {
					line = line sprintf(" %10s", ((k, j) in v) ? v[k, j] : "-")
					if (j > 1 && ((k, 1) in v) && ((k, j) in v) && v[k, 1] + 0 != 0) line = line sprintf(" (x%.2f)", v[k, j] / v[k, 1])
				}
				print line " " u[k]
			}
		}' "${logs[@]}"
}

failed=0
if [ "$PART" = soak ]; then
	pids=()
	for k in $KERNELS; do
		one "$k" &
		pids+=($!)
	done
	for p in "${pids[@]}"; do
		wait "$p" || failed=1
	done
elif [ "$PART" = cpu ]; then
	for k in $KERNELS; do
		n=0
		for set in $GATE_CPUSETS; do
			n=$((n + 1))
			pinned "$k" "$set" "$n" || failed=1
		done
	done
else
	for k in $KERNELS; do
		one "$k" || failed=1
	done
fi
if [ "$PART" = cpu ]; then
	for k in $KERNELS; do
		cpu_summary "$k"
	done
	grep -hE '^\s*--- FAIL' "$LOGS"/cpu-*.log | sed 's/^ */    /' && failed=1
elif [ "$PART" = gate ]; then
	for k in $KERNELS; do
		gate_summary "$k" "$LOGS/gate-$k.log" || failed=1
	done
else
	grep -hE '^vminit: kernel|STAGEPERF|STAGESOAK (baseline|end|[0-9]*m0s)|pl_announce|^\s*--- (FAIL|SKIP)' "$LOGS/$PART"-*.log | sed 's/^ *//' || true
fi
echo "logs: $LOGS"
exit $failed
