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
# Scope: explicit curl/wget file fetches in .github/workflows/*.yml, plus the
# direct pins inside the venv lock. Setup actions and package managers carry
# their own integrity story, and pip verifies the lock's transitive closure at
# install time; what this scan adds is that each direct pin's recorded digests
# are the ones PyPI actually publishes for that version (#553).
set -euo pipefail

root="$(cd -- "$(dirname -- "$0")/.." > /dev/null && pwd)"
workflows="$root/.github/workflows"
lock="$root/.github/toolchain/exporter-requirements.txt"
desktop="$workflows/desktop.yml"
status=0
warnings=0

detail() { echo "check-toolchain-pins: warning: $*"; warnings=$((warnings + 1)); }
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

  # 6. The digests recorded for the workflow's direct pins must be the ones PyPI
  # publishes for those exact versions. Checks 3 and 4 only prove that a hash is
  # present and that the lock pins the version the workflow names, which is the
  # exact hole a Renovate pip-requirements bump slips through: it rewrites the
  # version line and leaves the --hash of the release it replaced (#552, repaired
  # by hand in bfa2fc7). Only a proven mismatch fails: a lookup that cannot be
  # made (no curl, an offline runner, an HTTP error) is a warning, because pip's
  # own --require-hashes pass still verifies every artifact before it is sealed
  # into the app, and an outage on pypi.org should not turn an unrelated PR red.
  crosschecked=0
  if command -v curl > /dev/null 2>&1; then
    pypi_base="${PYPI_JSON_BASE_URL:-https://pypi.org/pypi}"
    pypi_timeout="${PYPI_FETCH_TIMEOUT:-20}"
    for spec in $(sed -nE 's/^[[:space:]]*(SIGNAL_EXPORT_SPEC|WHATSAPP_EXPORT_SPEC):[[:space:]]*"([^"]*)".*/\2/p' "$desktop"); do
      case "$spec" in
        *==*) ;;
        *) continue ;;
      esac
      base="${spec%%==*}"
      base="${base%%[*}"
      version="${spec#*==}"
      recorded="$(awk -v want="$base==$version" '
        /^[A-Za-z0-9][A-Za-z0-9._-]*(\[[^]]*\])?==/ {
          line = $1; sub(/\[.*\]/, "", line); wanted = (line == want)
        }
        wanted && /--hash=sha256:/ { sub(/^.*--hash=sha256:/, ""); print }
      ' "$lock")"
      # A pin with no recorded hash at all is already failed by check 3.
      [ -n "$recorded" ] || continue
      # PyPI's JSON API is addressed by the PEP 503 name: lowercased, with every
      # run of -_. collapsed to a single dash.
      path="$(printf '%s' "$base" | tr '[:upper:]' '[:lower:]' | tr '_.-' '-' | sed -E 's/-{2,}/-/g')"
      body="$(mktemp)"
      if ! curl -fsSL --max-time "$pypi_timeout" -o "$body" \
        "$pypi_base/$path/$version/json" > /dev/null 2>&1; then
        rm -f "$body"
        detail "could not read $pypi_base/$path/$version/json: $base==$version was not cross-checked"
        continue
      fi
      published="$(grep -oE '"sha256"[[:space:]]*:[[:space:]]*"[0-9a-f]{64}"' "$body" \
        | grep -oE '[0-9a-f]{64}' || true)"
      rm -f "$body"
      if [ -z "$published" ]; then
        detail "PyPI published no sha256 digest for $base==$version: the lock was not cross-checked for it"
        continue
      fi
      crosschecked=$((crosschecked + 1))
      matched=0
      for recorded_hash in $recorded; do
        if printf '%s\n' "$published" | grep -qxF "$recorded_hash"; then
          matched=1
          break
        fi
      done
      [ "$matched" -eq 1 ] || note "${lock#"$root"/}: no --hash of $base==$version matches any digest PyPI publishes for that version (a stale hash left behind by a bump?)"
    done
  else
    detail "curl is missing: the lock's direct pins were not cross-checked against PyPI"
  fi
fi

if [ "$status" -eq 0 ]; then
  caveat=""
  [ "$warnings" -eq 0 ] || caveat="; $warnings lookup warning(s) above"
  echo "check-toolchain-pins: ok ($(grep -c -- '--hash=sha256:' "$lock" 2>/dev/null || echo 0) hashes in the venv lock; every workflow download digest-checked; ${crosschecked:-0} direct pins cross-checked against PyPI$caveat)"
fi
exit "$status"
