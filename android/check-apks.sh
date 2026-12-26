#!/bin/sh
# Verify packaged values rather than trusting Gradle's input properties.
set -eu
expected=$1
prefix=$2
aapt=$(find "$ANDROID_HOME/build-tools" -type f -name aapt2 | sort -V | tail -1)
[ -x "$aapt" ] || { echo "Missing Android build-tools aapt2" >&2; exit 1; }
for abi in arm64-v8a armeabi-v7a x86 x86_64 universal; do
    apk="$prefix-$abi.apk"
    metadata=$("$aapt" dump badging "$apk")
    case "$metadata" in
        "package: name='com.thefeed.android' versionCode='$expected' "*) ;;
        *) echo "Unexpected package or versionCode in $apk (expected $expected)" >&2; exit 1 ;;
    esac
done
