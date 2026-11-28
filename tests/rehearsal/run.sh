#!/bin/sh
# Create a fresh isolated project. The candidate checkout is mounted read-only.
set -eu
cd "$(dirname "$0")/../.."
scratch=$(mktemp -d)
project="rf-rehearsal-$(basename "$scratch" | tr '[:upper:].' '[:lower:]-')"
compose() { docker compose -p "$project" -f tests/rehearsal/compose.yml "$@"; }
cleanup() {
    compose down -v
    rm -d "$scratch"
}
trap cleanup EXIT
compose up -d --wait
run() { compose exec -T toolchain "$@"; }
run go test -p 2 -count=1 -v ./...
run go test -p 2 -count=1 -race ./...
run go vet ./...
