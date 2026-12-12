#!/usr/bin/env bash
# Builds (unless --binary is given), Developer ID signs, verifies, and notarizes
# the macOS arm64 transcode node binary (silo-darwin-arm64).
#
# Run on macOS with Xcode command line tools and a Developer ID Application
# certificate in the active or --keychain keychain.
#
# Notarization uses either:
#   - App Store Connect API key environment variables:
#       APP_STORE_CONNECT_API_KEY_PATH
#       APP_STORE_CONNECT_API_KEY_KEY_ID
#       APP_STORE_CONNECT_API_KEY_ISSUER_ID
#   - or --keychain-profile <name> (stored with `xcrun notarytool store-credentials`).
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: scripts/sign-darwin-node.sh [options]

Options:
  --out PATH                 Output binary path (default: dist/silo-darwin-arm64)
  --binary PATH              Sign an existing darwin/arm64 binary instead of building
  --identity HASH_OR_NAME    Signing identity (default: Developer ID Application for --team-id)
  --team-id TEAM_ID          Apple Developer Team ID (default: $TEAM_ID)
  --identifier ID            Code signature identifier (default: org.siloserver.node.agent)
  --keychain PATH            Keychain to pass to codesign and security
  --keychain-profile NAME    notarytool keychain profile (local alternative to ASC env vars)
  --skip-notarize            Sign and verify only; do not submit to Apple's notary service
  -h, --help                 Show this help
EOF
}

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
out="${repo_root}/dist/silo-darwin-arm64"
binary=""
identity="${DEVELOPER_ID_IDENTITY:-}"
team_id="${TEAM_ID:-}"
identifier="${NODE_BUNDLE_IDENTIFIER:-org.siloserver.node.agent}"
keychain="${SIGNING_KEYCHAIN:-}"
keychain_profile="${NOTARY_KEYCHAIN_PROFILE:-}"
skip_notarize=0

while (($# > 0)); do
  case "$1" in
    --out)
      out="${2:?--out needs a value}"
      shift 2
      ;;
    --binary)
      binary="${2:?--binary needs a value}"
      shift 2
      ;;
    --identity)
      identity="${2:?--identity needs a value}"
      shift 2
      ;;
    --team-id)
      team_id="${2:?--team-id needs a value}"
      shift 2
      ;;
    --identifier)
      identifier="${2:?--identifier needs a value}"
      shift 2
      ;;
    --keychain)
      keychain="${2:?--keychain needs a value}"
      shift 2
      ;;
    --keychain-profile)
      keychain_profile="${2:?--keychain-profile needs a value}"
      shift 2
      ;;
    --skip-notarize)
      skip_notarize=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "scripts/sign-darwin-node.sh must run on macOS." >&2
  exit 1
fi

if [[ -z "$team_id" ]]; then
  echo "TEAM_ID (or --team-id) is required." >&2
  exit 1
fi

if [[ ! "$team_id" =~ ^[A-Z0-9]{10}$ ]]; then
  echo "Invalid Apple Team ID: ${team_id}" >&2
  exit 1
fi

if [[ ! "$identifier" =~ ^[A-Za-z0-9._-]+$ ]]; then
  echo "Invalid code signature identifier: ${identifier}" >&2
  exit 1
fi

# Resolve paths against the caller's working directory before any `make -C`.
mkdir -p "$(dirname "$out")"
out="$(cd "$(dirname "$out")" && pwd)/$(basename "$out")"
if [[ -n "$binary" ]]; then
  if [[ ! -f "$binary" ]]; then
    echo "Binary not found at ${binary}." >&2
    exit 1
  fi
  binary="$(cd "$(dirname "$binary")" && pwd)/$(basename "$binary")"
fi
if [[ -n "$keychain" && -f "$keychain" ]]; then
  keychain="$(cd "$(dirname "$keychain")" && pwd)/$(basename "$keychain")"
fi

if [[ -z "$identity" ]]; then
  find_args=(-v -p codesigning)
  if [[ -n "$keychain" ]]; then
    find_args+=("$keychain")
  fi
  identities="$(security find-identity "${find_args[@]}")"
  identity="$(printf '%s\n' "$identities" | awk -v team="(${team_id})" '/Developer ID Application:/ && index($0, team) { print $2; exit }')"
  if [[ -z "$identity" ]]; then
    echo "No valid Developer ID Application identity found for team ${team_id}." >&2
    exit 1
  fi
fi

if [[ -n "$binary" ]]; then
  if [[ ! "$binary" -ef "$out" ]]; then
    cp "$binary" "$out"
  fi
else
  # Disable Go VCS stamping so build metadata comes solely from BUILD_* ldflags,
  # matching the Docker Linux build where .git is excluded by .dockerignore.
  GOFLAGS="${GOFLAGS:+${GOFLAGS} }-buildvcs=false" \
    make -C "$repo_root" build-node-darwin NODE_DARWIN_OUT="$out"
fi

chmod 0755 "$out"

if ! file "$out" | grep -q 'Mach-O 64-bit executable arm64'; then
  echo "Expected a darwin/arm64 Mach-O executable at ${out}." >&2
  file "$out" >&2
  exit 1
fi

codesign_args=(
  --force
  --sign "$identity"
  --identifier "$identifier"
  --options runtime
  --timestamp
)
if [[ -n "$keychain" ]]; then
  codesign_args+=(--keychain "$keychain")
fi

codesign "${codesign_args[@]}" "$out"

# Verify integrity and the exact Developer ID requirement Silo Node enforces.
requirement="anchor apple generic and identifier \"${identifier}\" and certificate 1[field.1.2.840.113635.100.6.2.6] /* exists */ and certificate leaf[field.1.2.840.113635.100.6.1.13] /* exists */ and certificate leaf[subject.OU] = \"${team_id}\""
codesign --verify --strict --verbose=2 "$out"
codesign --verify --strict -R="$requirement" "$out"

details="$(codesign -dvvv "$out" 2>&1)"
if ! grep -Fq "Identifier=${identifier}" <<< "$details"; then
  echo "Signed binary identifier mismatch." >&2
  exit 1
fi
if ! grep -Fq "TeamIdentifier=${team_id}" <<< "$details"; then
  echo "Signed binary TeamIdentifier mismatch." >&2
  exit 1
fi
if ! grep -Eq 'flags=0x[0-9a-fA-F]+\(.*runtime.*\)' <<< "$details"; then
  echo "Signed binary does not have hardened runtime enabled." >&2
  exit 1
fi
if ! grep -Eq '^Timestamp=' <<< "$details"; then
  echo "Signed binary does not carry a secure timestamp." >&2
  exit 1
fi

if ((skip_notarize == 0)); then
  notary_auth=()
  if [[ -n "$keychain_profile" ]]; then
    notary_auth=(--keychain-profile "$keychain_profile")
  else
    asc_key_path="${APP_STORE_CONNECT_API_KEY_PATH:-}"
    asc_key_id="${APP_STORE_CONNECT_API_KEY_KEY_ID:-}"
    asc_issuer_id="${APP_STORE_CONNECT_API_KEY_ISSUER_ID:-}"
    if [[ -z "$asc_key_path" || -z "$asc_key_id" || -z "$asc_issuer_id" ]]; then
      echo "Notarization requires APP_STORE_CONNECT_API_KEY_PATH, APP_STORE_CONNECT_API_KEY_KEY_ID, and APP_STORE_CONNECT_API_KEY_ISSUER_ID (or --keychain-profile)." >&2
      exit 1
    fi
    notary_auth=(--key "$asc_key_path" --key-id "$asc_key_id" --issuer "$asc_issuer_id")
  fi

  tmp_dir="$(mktemp -d)"
  trap 'rm -rf "$tmp_dir"' EXIT
  zip_path="${tmp_dir}/silo-darwin-arm64.zip"
  # Standalone Mach-O binaries cannot be stapled; Apple's notary service hosts
  # the ticket keyed by CDHash once the zipped binary is accepted.
  ditto -c -k --keepParent "$out" "$zip_path"

  result_json="${tmp_dir}/notary-result.json"
  notary_rc=0
  xcrun notarytool submit "$zip_path" "${notary_auth[@]}" --wait --timeout 20m --output-format json > "$result_json" || notary_rc=$?

  status=""
  submission_id=""
  if [[ -s "$result_json" ]]; then
    status="$(python3 -c 'import json, sys
try:
    print(json.load(open(sys.argv[1])).get("status", ""))
except Exception:
    pass' "$result_json")"
    submission_id="$(python3 -c 'import json, sys
try:
    print(json.load(open(sys.argv[1])).get("id", ""))
except Exception:
    pass' "$result_json")"
  fi
  echo "Notarization submission ${submission_id:-unknown}: ${status:-exit ${notary_rc}}"

  if ((notary_rc != 0)) || [[ "$status" != "Accepted" ]]; then
    if [[ -s "$result_json" ]]; then
      cat "$result_json" >&2
    fi
    if [[ -n "$submission_id" ]]; then
      xcrun notarytool log "$submission_id" "${notary_auth[@]}" >&2 || true
    fi
    echo "Notarization failed (exit ${notary_rc}, status: ${status:-unknown})." >&2
    exit 1
  fi
fi

out_dir="$(dirname "$out")"
out_base="$(basename "$out")"
(
  cd "$out_dir"
  shasum -a 256 "$out_base" > "${out_base}.sha256"
  shasum -a 256 -c "${out_base}.sha256"
)
