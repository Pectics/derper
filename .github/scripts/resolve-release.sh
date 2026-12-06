#!/usr/bin/env bash
set -euo pipefail

upstream=repos/tailscale/tailscale
release_tag() {
    gh api "$upstream/releases/$1" |
        jq -er 'select(.draft == false and .prerelease == false) | .tag_name |
                select(test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))'
}

if [[ -z ${REQUESTED_VERSION:-} ]]; then
    version=$(release_tag latest)
else
    if [[ ! $REQUESTED_VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        printf 'Expected a stable release tag of the form vX.Y.Z.\n' >&2
        exit 1
    fi
    version=$(release_tag "tags/$REQUESTED_VERSION")
fi

build=true
publish=false
existing=false
promote=false
if [[ $CAN_PUBLISH == true ]]; then
    publish=true
    package="users/$GITHUB_REPOSITORY_OWNER/packages/container/derper"

    error_file=$(mktemp)
    trap 'rm -f "$error_file"' EXIT
    if ! versions=$(gh api --paginate --slurp \
        "$package/versions?per_page=100" 2>"$error_file"); then
        if ! grep -Fq '(HTTP 404)' "$error_file"; then
            cat "$error_file" >&2
            exit 1
        fi
        # The package does not exist on its first run.
        versions='[]'
    fi

    tags=$(jq -c --arg version "$version" \
        'first(.[][] | .metadata.container.tags | select(index($version))) // []' <<< "$versions")
    highest_published=$(jq -r \
        '.[][] | .metadata.container.tags[]? |
         select(test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))' <<< "$versions" | sort -V | tail -n 1)

    if ! jq -e 'index("latest") != null' <<< "$tags" >/dev/null &&
        [[ $(printf '%s\n' "$highest_published" "$version" | sort -V | tail -n 1) == "$version" ]]; then
        promote=true
    fi

    if jq -e --arg version "$version" 'index($version) != null' <<< "$tags" >/dev/null; then
        existing=true
        if [[ $GITHUB_EVENT_NAME == schedule ]]; then
            build=false
        fi
        if [[ $promote == false ]]; then
            publish=false
        fi
    fi
fi

revision=
if [[ $build == true ]]; then
    revision=$(gh api "$upstream/commits/$version" --jq .sha)
    [[ $revision =~ ^[a-f0-9]{40}$ ]]
fi

{
    printf 'version=%s\n' "$version"
    printf 'revision=%s\n' "$revision"
    printf 'build=%s\n' "$build"
    printf 'publish=%s\n' "$publish"
    printf 'existing=%s\n' "$existing"
    printf 'promote=%s\n' "$promote"
} >> "$GITHUB_OUTPUT"
