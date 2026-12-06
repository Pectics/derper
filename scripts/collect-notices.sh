#!/usr/bin/env bash
set -euo pipefail
output=$1
cp LICENSE "$output/Tailscale.txt"
cp PATENTS "$output/Tailscale-PATENTS.txt"
cp /usr/share/doc/ca-certificates/copyright "$output/ca-certificates.txt"
go_root=$(go env GOROOT)
mkdir "$output/Go"
cp "$go_root/LICENSE" "$go_root/PATENTS" "$output/Go/"

modules=$(go list -mod=readonly -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/derper |
    sed '/^$/d' | sort -u)
while read -r module directory; do
    if [[ -z $module ]]; then
        continue
    fi
    mapfile -d '' -t notices < <(
        find "$directory" -maxdepth 1 -regextype posix-extended -type f \
            -iregex '.*/(license|notice|copying|copyright|patents)(\.[^/]+)?' -print0
    )
    if ((${#notices[@]} == 0)); then
        printf 'No notice files found for %s\n' "$module" >&2
        exit 1
    fi
    mkdir -p "$output/modules/$module"
    cp "${notices[@]}" "$output/modules/$module/"
done <<< "$modules"
