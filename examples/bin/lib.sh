# What the scripts of examples/bin share. Each script sources it first:
#
#   . "$(dirname "$0")/lib.sh"
#
# It reads examples/config.env, and examples/build/fleet.env once
# examples/bin/connect has written it, and sets:
#
#   ROOT      the repository's root
#   EXAMPLES  examples/
#   BUILD     examples/build, where everything the examples make is kept
#   ARCH      the device's architecture by the image builder's names
#             (aarch64, x86_64), PLATFORM_ARCH by the registry's (arm64, amd64)
#
# Everything a script prints for a person goes to stderr; stdout carries
# only what a script is asked for, so that it can be piped.

set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
EXAMPLES=$ROOT/examples
BUILD=$EXAMPLES/build

# shellcheck source=../config.env
. "$EXAMPLES/config.env"
if [ -f "$BUILD/fleet.env" ]; then
    # shellcheck source=/dev/null
    . "$BUILD/fleet.env"
fi

ARCH=$(uname -m | sed -e 's/^arm64$/aarch64/' -e 's/^amd64$/x86_64/')
case $ARCH in
    aarch64) PLATFORM_ARCH=arm64 ;;
    *) PLATFORM_ARCH=amd64 ;;
esac

say() { printf '%s\n' "$*" >&2; }
die() { printf '%s: %s\n' "$(basename "$0")" "$*" >&2; exit 1; }

# need <program>...: dies naming the first program that is not on PATH.
need() {
    for program in "$@"; do
        command -v "$program" >/dev/null || die "$program is not on PATH"
    done
}

# where: local or openshift, as examples/bin/connect set it.
where() {
    [ -n "${EXAMPLES_ENV:-}" ] || die "no fleet service is connected: run examples/bin/connect local, or examples/bin/connect openshift <namespace>"
    printf '%s\n' "$EXAMPLES_ENV"
}

# fleetctl, built from this checkout into examples/build/bin with the token
# prefix that makes it read FLEETCTL_* (as the root Makefile builds it).
FLEETCTL=$BUILD/bin/fleetctl
fleetctl() {
    if [ ! -x "$FLEETCTL" ]; then
        need go
        say "building $FLEETCTL"
        (cd "$ROOT" && go build -ldflags "-X github.com/txsvc/apikit/internal/cli.TokenPrefix=fleetctl" \
            -o "$FLEETCTL" ./cmd/fleetctl) >&2
    fi
    "$FLEETCTL" "$@"
}

# image_ref <program> <version>: the pinned reference of an example image
# that examples/bin/images pushed.
image_ref() {
    local file=$BUILD/images/$2.json
    [ -f "$file" ] || die "there are no images of version $2: build them with examples/bin/images $2"
    jq -er --arg p "$1" '.[$p]' "$file" || die "$file names no image $1"
}

# os_json <version>: what examples/bin/os-image recorded of the OS image of
# that version.
os_json() {
    local file=$BUILD/os/$1/os.json
    [ -f "$file" ] || die "there is no OS image of version $1: build it with examples/bin/os-image $1"
    cat "$file"
}
