# Sourced from the repo root. Volumi is built with exactly this Go version.
# Either have it on PATH, or unpack it from https://go.dev/dl/ into VOLUMI_GO, check its SHA-256 there, and add
# empty folders mod and cache. That copy is used by Volumi only.
VOLUMI_GO=${VOLUMI_GO:-$PWD/.local-build/go1.26.12}
if [ -x "$VOLUMI_GO/go/bin/go" ]; then
    export PATH="$VOLUMI_GO/go/bin:$PATH" GOMODCACHE="$VOLUMI_GO/mod" GOCACHE="$VOLUMI_GO/cache"
fi
unset GOROOT GOFLAGS
export GOTOOLCHAIN=local GOENV=off
[ "$(go env GOVERSION 2>/dev/null)" = go1.26.12 ] || { echo "Volumi needs Go 1.26.12, on PATH or in $VOLUMI_GO/go" >&2; exit 1; }
