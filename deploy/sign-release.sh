#!/usr/bin/env bash
set +x
set -euo pipefail

if (( $# != 3 )); then
    echo "Usage: sign-release.sh VERSION BUILD_DIR RELEASE_DIR" >&2
    exit 1
fi
version=$1
build=$2
dest=$3
source_file=${YABOT_RELEASE_PUBLIC_KEY_FILE:-${BASH_SOURCE[0]%/*}/../cmd/yabot/release.go}

rm -f -- "$dest/manifest.json.sig"
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-edge\.[0-9]+)?$ ]]; then
    echo "Invalid release version" >&2
    exit 1
fi
: "${YABOT_RELEASE_KEY:?YABOT_RELEASE_KEY is empty}"

export -n YABOT_RELEASE_KEY
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
(umask 077; printf '%s\n' "$YABOT_RELEASE_KEY" > "$tmp/key")
unset YABOT_RELEASE_KEY

expected=
pattern='^const releasePublicKey = "([^"]+)"[[:space:]]*$'
while IFS= read -r line || [[ -n $line ]]; do
    if [[ $line =~ $pattern ]]; then
        expected=${BASH_REMATCH[1]}
        break
    fi
done < "$source_file"

openssl pkey -in "$tmp/key" -passin pass: -pubout -outform DER -out "$tmp/public.der"
actual=$(base64 -w0 < "$tmp/public.der")
# The Ed25519 SubjectPublicKeyInfo header is 12 bytes, aligned to a base64 boundary.
if [[ -z $expected || $actual != "MCowBQYDK2VwAyEA$expected" ]]; then
    echo "Signing key does not match releasePublicKey" >&2
    exit 1
fi

mkdir -p -- "$dest"
manifest=$dest/manifest.json
{
    printf '{\n  "version": "%s",\n  "files": {\n' "$version"
    separator=
    for arch in amd64 arm64; do
        name=yabot-linux-$arch
        cp -- "$build/linux_$arch/yabot" "$dest/$name"
        size=$(stat -c %s -- "$dest/$name")
        hash=$(sha256sum < "$dest/$name")
        printf '%s    "linux/%s": {"name": "%s", "size": %s, "sha256": "%s"}' \
            "$separator" "$arch" "$name" "$size" "${hash%% *}"
        separator=$',\n'
    done
    printf '\n  }\n}\n'
} > "$manifest"

openssl pkeyutl -sign -rawin -inkey "$tmp/key" -in "$manifest" -out "$tmp/signature"
openssl pkeyutl -verify -rawin -pubin -keyform DER -inkey "$tmp/public.der" \
    -in "$manifest" -sigfile "$tmp/signature"
mv -- "$tmp/signature" "$manifest.sig"
