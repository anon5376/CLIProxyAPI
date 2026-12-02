#!/usr/bin/env bash
set -euo pipefail

here=$(cd -- "$(dirname -- "$0")" && pwd -P)
repo=$(git -C "$here" rev-parse --show-toplevel)
baseline=dbe641f286a489ecb39e3c041c554371e6add864
candidate=52532d8f3d082d21360a192c6d76c8783847de97
# QUALIFY_GATE optionally names a command that wraps each build and test run.
gate=()
if [[ -n "${QUALIFY_GATE:-}" ]]; then
    [[ -x "$QUALIFY_GATE" ]] || { echo "QUALIFY_GATE is not executable: $QUALIFY_GATE" >&2; exit 1; }
    gate=("$QUALIFY_GATE")
fi
command -v go >/dev/null
command -v node >/dev/null
git -C "$repo" cat-file -e "$baseline^{commit}"
git -C "$repo" cat-file -e "$candidate^{commit}"

run_dir=$(mktemp -d "${TMPDIR:-/tmp}/devin-qualification.XXXXXXXX")
echo "Evidence and temporary builds: $run_dir"

qualify() {
    local label=$1 revision=$2 trial="$run_dir/$1"
    mkdir -p "$trial/source" || return
    if ! git -C "$repo" archive "$revision" | tar -x -C "$trial/source"; then
        echo "$label $revision: source extraction failed" >&2
        return 1
    fi
    echo "$label $revision: building"
    if ! (
        cd "$trial/source" &&
        GOMAXPROCS=2 ${gate[@]+"${gate[@]}"} go build -p=2 -buildvcs=false \
            -ldflags "-X main.Version=$label -X main.Commit=$revision" \
            -o "$trial/cli-proxy-api" ./cmd/server
    ) 2>&1 | tee "$trial/build.log"; then
        echo "$label $revision: build failed" >&2
        return 1
    fi
    echo "$label $revision: checking loopback Devin route"
    node "$here/fixture.mjs" "$trial/cli-proxy-api" "$trial" | tee "$trial/result.json"
}

fixture_status=0
qualify baseline "$baseline" || fixture_status=1
qualify v8.1.11 "$candidate" || fixture_status=1
if (( fixture_status == 0 )); then
    if diff -u "$run_dir/baseline/result.json" "$run_dir/v8.1.11/result.json"; then
        echo 'No differences in recorded behavior.'
    else
        diff_status=$?
        if (( diff_status > 1 )); then
            exit "$diff_status"
        fi
    fi
fi

check_suite() {
    local label=$1 trial="$run_dir/$1"
    echo "$label: running the full Go suite"
    (
        cd "$trial/source" &&
        GOMAXPROCS=2 ${gate[@]+"${gate[@]}"} go test -p=2 ./...
    ) 2>&1 | tee "$trial/suite.log"
}

suite_status=0
check_suite baseline || suite_status=1
check_suite v8.1.11 || suite_status=1
exit "$(( fixture_status || suite_status ))"
