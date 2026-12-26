#!/bin/sh
# Use the same commit count for APKs and Play bundles. The optional
# latest Play code is a publishing guard, never a source of increments.
set -eu
fail() { echo "$1" >&2; exit 1; }
[ "$#" -le 1 ] || fail "Expected at most one Play versionCode"
[ "$(git rev-parse --is-shallow-repository)" = false ] || fail "Full Git history required"
count=$(git rev-list --count HEAD)
[ "$count" -gt 1 ] && [ "$count" -le 2100000000 ] || fail "Invalid Android commit count"
if [ "$#" -eq 1 ]; then
    latest=$1
    case "$latest" in
        ''|*[!0-9]*|0?*) fail "Invalid Google Play versionCode" ;;
    esac
    [ "${#latest}" -le 10 ] || fail "Google Play versionCode too large"
    [ "$latest" -lt "$count" ] || fail "Play versionCode $latest already matches or exceeds $count. Select a newer commit."
fi
echo "$count"
