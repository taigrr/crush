#!/usr/bin/env bash
# Model-checks every TLA+ config in this directory with goat and compares the
# result to the "\* expect: <status>" line in the .cfg. Configs that model the
# current code with a known defect expect a violation; once the Go fix lands,
# flip the expectation to ok. Exits non-zero on any mismatch.
#
# Configs run in parallel (TLA_JOBS, default half the cores) and each is
# killed after TLA_TIMEOUT seconds (default 300): goat itself has no time
# limit, so a model whose state space is unbounded would otherwise run
# forever. Pass config names to check only those.
set -uo pipefail

cd "$(dirname "$0")"
goatbin="${TMPDIR:-/tmp}/goat-v0.0.1"
if [[ ! -x "$goatbin" ]]; then
	GOBIN=$(dirname "$goatbin") go install github.com/taigrr/goat/cmd/goat@v0.0.1 && mv "$(dirname "$goatbin")/goat" "$goatbin" || exit 1
fi

status_name() {
	case "$1" in
	0) echo ok ;;
	10) echo assumption ;;
	11) echo deadlock ;;
	12) echo safety ;;
	13) echo liveness ;;
	143) echo timeout ;;
	150) echo parse-error ;;
	151) echo config-error ;;
	*) echo "exit-$1" ;;
	esac
}

# check_one runs one config and prints a PASS/FAIL line.
check_one() {
	local cfg=$1 spec expect flags=() pid watchdog rc got
	spec=$(sed -n 's/^\\\* spec: *//p' "$cfg")
	spec=${spec:-${cfg%.cfg}}
	expect=$(sed -n 's/^\\\* expect: *//p' "$cfg")
	expect=${expect:-ok}
	if grep -q '^CHECK_DEADLOCK FALSE' "$cfg"; then
		flags+=(-deadlock)
	fi
	"$goatbin" "${flags[@]}" -config "$cfg" "$spec.tla" >/tmp/goat-"$cfg".log 2>&1 &
	pid=$!
	(
		trap 'kill "$s" 2>/dev/null; exit 0' TERM
		sleep "${TLA_TIMEOUT:-300}" &
		s=$!
		wait "$s"
		kill "$pid" 2>/dev/null
	) &
	watchdog=$!
	wait "$pid"
	rc=$?
	kill "$watchdog" 2>/dev/null
	wait "$watchdog" 2>/dev/null
	got=$(status_name "$rc")
	if [[ "$got" == "$expect" ]]; then
		printf 'PASS  %-44s %s\n' "$cfg" "$got"
	elif [[ "$got" == timeout ]]; then
		printf 'FAIL  %-44s timed out after %ss (log: /tmp/goat-%s.log)\n' "$cfg" "${TLA_TIMEOUT:-300}" "$cfg"
	else
		printf 'FAIL  %-44s expected %s, got %s (log: /tmp/goat-%s.log)\n' "$cfg" "$expect" "$got" "$cfg"
	fi
}
export -f check_one status_name
export goatbin

cfgs=("$@")
if [[ ${#cfgs[@]} -eq 0 ]]; then
	cfgs=(*.cfg)
fi
jobs=${TLA_JOBS:-$(($(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4) / 2))}
out=$(printf '%s\n' "${cfgs[@]}" | xargs -P "$((jobs > 0 ? jobs : 1))" -I{} bash -c 'check_one "$1"' _ {} | sort -k2)
printf '%s\n' "$out"
! grep -q '^FAIL' <<<"$out"
