#!/usr/bin/env bash
# Build the operand image of one Riak version from versions.json for the local platform.
#
#   images/riak/build.sh 3.2.6 [image:tag [docker build arguments...]]
#                                              # default tag: ghcr.io/marthydavid/riak:<version>
#   images/riak/build.sh --rpm-only 3.4.2      # only the RPM of a source-built version
#
# Versions with "source_commit" are compiled first (about 15 minutes), into images/riak/packages;
# an RPM that is already there is reused. RIAK_RPM_CACHE_ARGS adds arguments to that build.
set -euo pipefail
cd "$(dirname "$0")"

rpm_only=0
if [[ "${1:-}" == --rpm-only ]]; then rpm_only=1; shift; fi
version="${1:?usage: $0 [--rpm-only] <version> [image:tag]}"
image="${2:-ghcr.io/marthydavid/riak:$version}"

field() { jq -er --arg v "$version" --arg f "$1" '.[] | select(.riak_version == $v) | .[$f] // ""' versions.json; }
rhel="$(field rhel_version)" || { echo "Riak $version is not in versions.json" >&2; exit 1; }
commit="$(field source_commit)"

args=(--build-arg "RHEL_VERSION=$rhel")
if [[ -n "$commit" ]]; then
    if ! ls packages/riak-"$version".*."$(uname -m)".rpm >/dev/null 2>&1; then
        # shellcheck disable=SC2086  # intentional splitting of the extra arguments
        docker buildx build ${RIAK_RPM_CACHE_ARGS:-} \
            --build-arg "RHEL_VERSION=$rhel" --build-arg "RIAK_VERSION=$version" --build-arg "RIAK_COMMIT=$commit" \
            --output type=local,dest=packages source
    fi
    args+=(--build-arg RIAK_BASE=base-source)
else
    args+=(--build-arg "AMZN_VERSION=$(field amzn_version)"
        --build-arg "AMD64_RPM_URL=$(field amd64_pkg)" --build-arg "AMD64_RPM_SHA256=$(field amd64_sha256)"
        --build-arg "ARM64_PKG_URL=$(field arm64_pkg)" --build-arg "ARM64_PKG_SHA256=$(field arm64_sha256)")
fi
[[ "$rpm_only" == 1 ]] || docker build --load -t "$image" "${args[@]}" "${@:3}" .
