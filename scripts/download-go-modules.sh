#!/usr/bin/env bash
set -euo pipefail

attempts=${LAMPYR_GO_DOWNLOAD_ATTEMPTS:-3}
delay=${LAMPYR_GO_DOWNLOAD_RETRY_DELAY:-2}

if [[ ! "$attempts" =~ ^([1-9]|10)$ ]]; then
    printf 'download-go-modules: LAMPYR_GO_DOWNLOAD_ATTEMPTS must be an integer in 1..10: %s\n' "$attempts" >&2
    exit 2
fi
if [[ ! "$delay" =~ ^(0|[1-9][0-9]?)$ ]] || (( 10#$delay > 60 )); then
    printf 'download-go-modules: LAMPYR_GO_DOWNLOAD_RETRY_DELAY must be an integer in 0..60: %s\n' "$delay" >&2
    exit 2
fi

child_pid=
stop() {
    local code=$1
    if [[ -n "$child_pid" ]]; then
        kill -TERM "$child_pid" 2>/dev/null || true
        wait "$child_pid" 2>/dev/null || true
    fi
    exit "$code"
}
trap 'stop 130' INT
trap 'stop 143' TERM

repo_root=$(realpath "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)")
if [[ -n "${LAMPYR_GO_MODULES:-}" ]]; then
    mapfile -t module_files <<<"$LAMPYR_GO_MODULES"
else
    mapfile -t module_files < <(git -C "$repo_root" ls-files -- 'go.mod' '**/go.mod')
fi
if (( ${#module_files[@]} == 0 )); then
    echo "download-go-modules: no tracked go.mod files found" >&2
    exit 2
fi

for module_file in "${module_files[@]}"; do
    if [[ ! "$module_file" =~ ^([A-Za-z0-9._+-]+/)*go\.mod$ ||
        "$module_file" == /* ||
        "$module_file" == *"/../"* ||
        "$module_file" == "../"* ]]; then
        printf 'download-go-modules: unsafe module path: %s\n' "$module_file" >&2
        exit 2
    fi
    candidate="$repo_root/$module_file"
    resolved=$(realpath -e "$candidate" 2>/dev/null || true)
    if [[ -z "$resolved" || ! -f "$resolved" || -L "$candidate" || "$resolved" != "$repo_root/"* ]]; then
        printf 'download-go-modules: module path is not a regular file inside the checkout: %s\n' "$module_file" >&2
        exit 2
    fi
    module_dir=$(dirname "$resolved")

    status=0
    for (( attempt = 1; attempt <= 10#$attempts; attempt++ )); do
        status=0
        env \
            GOENV=off \
            GOPRIVATE= \
            GONOPROXY= \
            GONOSUMDB= \
            GOPROXY=https://proxy.golang.org \
            GOSUMDB=sum.golang.org \
            GOWORK=off \
            go -C "$module_dir" mod download all &
        child_pid=$!
        wait "$child_pid" || status=$?
        child_pid=
        if (( status == 0 )); then
            break
        fi
        if (( status >= 128 )); then
            exit "$status"
        fi
        if (( attempt < 10#$attempts )); then
            sleep $(( attempt * 10#$delay )) &
            child_pid=$!
            wait "$child_pid" || exit "$?"
            child_pid=
        fi
    done
    if (( status != 0 )); then
        exit "$status"
    fi
done
