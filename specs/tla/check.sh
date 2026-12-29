#!/usr/bin/env bash
# Model-checks every TLA+ config in this directory with goat and compares the
# result to the "\* expect: <status>" line in the .cfg. Configs that model the
# current code with a known defect expect a violation; once the Go fix lands,
# flip the expectation to ok. Exits non-zero on any mismatch.
set -uo pipefail

cd "$(dirname "$0")"
goatbin="${TMPDIR:-/tmp}/goat-v0.0.1"
if [[ ! -x "$goatbin" ]]; then
	GOBIN=$(dirname "$goatbin") go install github.com/taigrr/goat/cmd/goat@v0.0.1 && mv "$(dirname "$goatbin")/goat" "$goatbin" || exit 1
fi
goat=("$goatbin")
fail=0

status_name() {
	case "$1" in
	0) echo ok ;;
	10) echo assumption ;;
	11) echo deadlock ;;
	12) echo safety ;;
	13) echo liveness ;;
	150) echo parse-error ;;
	151) echo config-error ;;
	*) echo "exit-$1" ;;
	esac
}

for cfg in *.cfg; do
	spec=$(sed -n 's/^\\\* spec: *//p' "$cfg")
	spec=${spec:-${cfg%.cfg}}
	expect=$(sed -n 's/^\\\* expect: *//p' "$cfg")
	expect=${expect:-ok}
	flags=()
	if grep -q '^CHECK_DEADLOCK FALSE' "$cfg"; then
		flags+=(-deadlock)
	fi
	"${goat[@]}" "${flags[@]}" -config "$cfg" "$spec.tla" >/tmp/goat-"$cfg".log 2>&1
	got=$(status_name $?)
	if [[ "$got" == "$expect" ]]; then
		printf 'PASS  %-40s %s\n' "$cfg" "$got"
	else
		printf 'FAIL  %-40s expected %s, got %s (log: /tmp/goat-%s.log)\n' "$cfg" "$expect" "$got" "$cfg"
		fail=1
	fi
done
exit $fail
