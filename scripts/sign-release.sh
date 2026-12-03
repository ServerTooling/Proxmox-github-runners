#!/usr/bin/env bash
# Signs a SHA256SUMS file for pve-runners releases and images with the Android app's release key
# (the same keystore secrets .github/workflows/release.yml signs the APK with), writing FILE.sig as
# base64 RSA PKCS#1 v1.5 over SHA-256, which internal/update verifies.
#
#   scripts/sign-release.sh check        only check the key matches packaging/update-key.pub
#   scripts/sign-release.sh FILE         check, then sign FILE
#
# Needs ANDROID_KEYSTORE_BASE64, ANDROID_KEYSTORE_PASSWORD, ANDROID_KEY_ALIAS, ANDROID_KEY_PASSWORD.
# Hosts trust packaging/update-key.pub (built into the binary), so a keystore whose public key differs
# refuses to sign instead of quietly changing what hosts trust. Key files live only in a private temp
# folder that is removed on exit; passwords are passed through the environment, never argv or logs.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."

for v in ANDROID_KEYSTORE_BASE64 ANDROID_KEYSTORE_PASSWORD ANDROID_KEY_ALIAS ANDROID_KEY_PASSWORD; do
  if [ -z "${!v:-}" ]; then
    echo "::error::Repository secret $v is missing; see pve-runners/README.md > Releases. Nothing was signed." >&2
    exit 1
  fi
done

dir="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/pve-runners-sign.XXXXXX")"
trap 'rm -rf "$dir"' EXIT

printf '%s' "$ANDROID_KEYSTORE_BASE64" | base64 -d > "$dir/release.jks"
# PKCS12 wants one password for the store and the key, so the export reuses the store password.
keytool -importkeystore -noprompt \
  -srckeystore "$dir/release.jks" -srcstorepass:env ANDROID_KEYSTORE_PASSWORD \
  -srcalias "$ANDROID_KEY_ALIAS" -srckeypass:env ANDROID_KEY_PASSWORD \
  -destkeystore "$dir/release.p12" -deststoretype PKCS12 \
  -deststorepass:env ANDROID_KEYSTORE_PASSWORD -destkeypass:env ANDROID_KEYSTORE_PASSWORD > /dev/null
openssl pkcs12 -in "$dir/release.p12" -nocerts -nodes -passin env:ANDROID_KEYSTORE_PASSWORD -out "$dir/key.pem" 2> /dev/null

pub="$(openssl pkey -in "$dir/key.pem" -pubout -outform DER | base64 -w0)"
if [ "$pub" != "$(tr -d ' \n' < packaging/update-key.pub)" ]; then
  echo "::error::The app's signing key doesn't match pve-runners/packaging/update-key.pub; nothing was signed." >&2
  exit 1
fi
[ "${1:-}" = check ] && exit 0

file="$1"
openssl dgst -sha256 -sign "$dir/key.pem" -out "$dir/sig" "$file"
openssl pkey -in "$dir/key.pem" -pubout -out "$dir/pub.pem"
openssl dgst -sha256 -verify "$dir/pub.pem" -signature "$dir/sig" "$file" > /dev/null
base64 -w0 "$dir/sig" > "$file.sig"
echo >> "$file.sig"
