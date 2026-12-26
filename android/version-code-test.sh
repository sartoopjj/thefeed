#!/bin/sh
# Exercise the release policy without network access or Play credentials.
set -eu
cd "$(dirname "$0")"
git() {
    case "$1" in
        rev-parse) echo "$shallow" ;;
        rev-list) echo "$commits" ;;
        *) exit 1 ;;
    esac
}
calculate() (
    . ./version-code.sh
)
expect() {
    want=$1
    shift
    got=$(calculate "$@")
    [ "$got" = "$want" ] || { echo "Expected $want, got $got" >&2; exit 1; }
}
reject() {
    if calculate "$@" >/dev/null 2>&1; then
        echo "Unexpected success for count $commits" >&2
        exit 1
    fi
}
shallow=true
commits=444
reject
reject 20
shallow=false
# Direct APKs and Play bundles for the same commit must agree.
expect 444
expect 444 0
expect 444 21
expect 444 443
for invalid in '' -1 08 '1 2' x 444 445 2100000000 9223372036854775807 999999999999999999999999; do
    reject "$invalid"
done
reject 1 2
commits=445
expect 445
expect 445 444
reject 445
commits=2100000000
expect 2100000000
expect 2100000000 2099999999
reject 2100000000
commits=2100000001
reject
commits=1
reject
echo "Android version code tests passed"
