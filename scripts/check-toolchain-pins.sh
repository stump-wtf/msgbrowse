#!/usr/bin/env bash
# Guard the bundled-toolchain supply chain (#140).
#
# The desktop bundle fetches build-time artifacts (python-build-standalone,
# imessage-exporter, Syncthing) plus a Python dependency closure. A version pin
# only proves the response arrived under the name we asked for, so every fetch
# also carries a sha256 that is checked before the artifact is extracted, run or
# sealed into the signed .app (ADR-0020 "pinned, hash-verified sources in CI").
# This is the static half of that promise: it fails a PR whose workflow added a
# download without a digest check, kept a malformed digest, or drifted a version
# pin away from the hash lock that installs it.
#
# Scope: explicit curl/wget file fetches in .github/workflows/*.yml. Setup
# actions and package managers carry their own integrity story; the Python
# closure is covered by the lock rather than by this scan.
set -euo pipefail

root="$(cd -- "$(dirname -- "$0")/.." > /dev/null && pwd)"
workflows="$root/.github/workflows"
lock="$root/.github/toolchain/exporter-requirements.txt"
desktop="$workflows/desktop.yml"
status=0

note() { echo "check-toolchain-pins: $*"; status=1; }

# 1. Every explicit download is digest-verified inside the same step: a curl in
# one step and a shasum in another does not make that download safe to extract.
for wf in "$workflows"/*.yml; do
  [ -e "$wf" ] || continue
  rel="${wf#"$root"/}"
  while IFS= read -r problem; do
    [ -n "$problem" ] && note "$problem"
  done < <(awk -v file="$rel" '
    /^[[:space:]]*-[[:space:]]*(name|uses):/ { step++; pending[step] = ""; next }
    {
      if ($0 ~ /(curl|wget)/ && $0 ~ /[[:space:]]-o[[:space:]]/) {
        dest = $0
        sub(/^.*[[:space:]]-o[[:space:]]+/, "", dest)
        sub(/[[:space:]].*$/, "", dest)
        gsub(/"/, "", dest)
        pending[step] = dest
      }
      if ($0 ~ /(shasum[[:space:]]+-a[[:space:]]+256|sha256sum)[[:space:]]+(-c|--check)/) {
        line = $0
        gsub(/"/, "", line)
        if (pending[step] != "" && index(line, pending[step]) > 0) pending[step] = ""
      }
    }
    END {
      for (s in pending)
        if (pending[s] != "")
          print file ": a step downloads " pending[s] " without checking a pinned sha256"
    }
  ' "$wf")
done

# 2. Every pinned digest is a full lowercase sha256, never a placeholder or a
# truncated paste from a release page.
for wf in "$workflows"/*.yml; do
  [ -e "$wf" ] || continue
  rel="${wf#"$root"/}"
  while IFS= read -r entry; do
    lineno="${entry%%:*}"
    rest="${entry#*:}"
    var="${rest%%:*}"
    value="${rest#*:}"
    value="${value%\"}"
    value="${value#*\"}"
    printf '%s' "$value" | grep -qxE '[0-9a-f]{64}' \
      || note "$rel:$lineno: ${var##* } is not a full lowercase sha256"
  done < <(grep -nE '^[[:space:]]*[A-Z0-9_]*SHA256[A-Z0-9_]*:[[:space:]]*"' "$wf" || true)
done

# 3. The venv lock is hash-complete: a pinned requirement without a --hash makes
# pip resolve that package freely, which is what the lock exists to prevent.
if [ -f "$lock" ]; then
  while IFS= read -r problem; do
    [ -n "$problem" ] && note "$problem"
  done < <(awk -v file="${lock#"$root"/}" '
    /^[A-Za-z0-9][A-Za-z0-9._-]*(\[[^]]*\])?==/ {
      if (pin != "" && hashes == 0) print file ": " pin " is pinned without any --hash"
      pin = $1; hashes = 0
    }
    /--hash=sha256:/ { hashes++ }
    END { if (pin != "" && hashes == 0) print file ": " pin " is pinned without any --hash" }
  ' "$lock")
else
  note "${lock#"$root"/}: missing — the bundled venv must install from a hash lock"
fi

# 4. The workflow's direct exporter pins must be versions the lock pins, so a
# bump that forgets to regenerate the lock fails here instead of mid-build.
if [ -f "$desktop" ] && [ -f "$lock" ]; then
  for spec in $(sed -nE 's/^[[:space:]]*(SIGNAL_EXPORT_SPEC|WHATSAPP_EXPORT_SPEC):[[:space:]]*"([^"]*)".*/\2/p' "$desktop"); do
    case "$spec" in
      *==*)
        base="${spec%%==*}"
        base="${base%%[*}"
        version="${spec#*==}"
        grep -qE "^${base}==${version}([[:space:]]|\\\\|$)" "$lock" \
          || note "${lock#"$root"/}: does not pin $base==$version that the workflow installs"
        ;;
      *) note "${desktop#"$root"/}: $spec is not an exact version pin" ;;
    esac
  done

  # 5. Reading that lock without --require-hashes would ignore its hashes entirely.
  while IFS= read -r lineno; do
    [ -n "$lineno" ] || continue
    line="$(sed -n "${lineno}p" "$desktop")"
    case "$line" in
      *--require-hashes*) ;;
      *) note "${desktop#"$root"/}:$lineno: pip install reads a requirements file without --require-hashes" ;;
    esac
  done < <(grep -nE 'pip["]?[[:space:]]+install' "$desktop" | grep -E -- '[[:space:]]-r[[:space:]]' | cut -d: -f1 || true)
fi

if [ "$status" -eq 0 ]; then
  echo "check-toolchain-pins: ok ($(grep -c -- '--hash=sha256:' "$lock" 2>/dev/null || echo 0) hashes in the venv lock; every workflow download digest-checked)"
fi
exit "$status"
