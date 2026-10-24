# ADR-0033: Release publishing surface — registries, artifact targets, and notes

- **Status:** Proposed
- **Date:** 2026-10-23
- **Related:**
  - [ADR-0019](0019-gitea-primary-github-publishing.md) — Gitea-primary with
    GitHub as the public publishing mirror; this ADR fixes the concrete
    publish targets ADR-0019 left at the `joestump` naming that predates the
    move to the `stump.wtf` / `stump-wtf` orgs.
  - [SPEC-0012](../openspec/specs/release-publishing/spec.md) — the
    requirements this implements; its text still names `joestump/...`
    paths, which are stale.
  - issue #112 — the container-publishing tracker; #218 — the Epic A
    convergence epic; #545 — the owner-only `GHCR_TOKEN` step.
  - [ADR-0032](0032-container-capability-boundary.md) — the published image
    is serve-only, so the release image is the server binary and nothing
    more.

## Context and Problem Statement

SPEC-0012 requires every `v*` tag to produce multi-arch container images
and a release with binaries, but three questions were never answered
anywhere after Epic A changed the org names, and #112's body carries the
pre-cutover answers:

1. Do ghcr.io and GitHub Releases still apply post-Epic-A, or does
   Gitea-primary mean publishing moves to Gitea only?
2. What are the concrete image paths now that `joestump/msgbrowse` names
   nothing on either forge?
3. Where do release notes come from — hand-written or derived
   (design.md lists this as an open question)?

Meanwhile the repo grew a release train (`auto-release.yaml`): every push
to `main` cuts the next patch tag, and the GitHub-side release
(`desktop.yml`) publishes the desktop artifacts the Homebrew tap pins.
What remains missing is the container leg and CLI/server binary assets.

## Decision Drivers

- Users on GitHub still expect `ghcr.io` pulls and Release binaries; a
  LAN path that never leaves the box is required for StumpCloud deploys.
- One build must serve both registries at the same digest, or "latest"
  forks into two truths.
- The train tags automatically, so publishing must be dispatch-driven on
  Gitea (automated tag pushes deliver no tag events on this instance).
- No new secrets: reuse `REGISTRY_TOKEN` for the Gitea registry and the
  one gated owner secret (`GHCR_TOKEN`) for everything GitHub-side.

## Considered Options

1. **Keep both publishing surfaces, Gitea-side driven** — publish to
   `gitea.stump.rocks/stump.wtf/msgbrowse` and `ghcr.io/stump-wtf/msgbrowse`
   from one `.gitea/workflows/release.yml`, plus releases on both forges.
2. **Gitea-only publishing** — drop ghcr.io and GitHub Releases once Epic A
   completes; contradicts SPEC-0012's requirements and removes the public
   pull path for outside users.
3. **GitHub-side publishing on mirrored tags** — build in GitHub Actions;
   puts release builds back on hosted minutes, contradicting ADR-0019.

## Decision Outcome

Chosen option 1, concretely:

- **ghcr.io and GitHub Releases stay.** Gitea is canonical; GitHub remains
  the public face (ADR-0019 unchanged).
- **Image paths:** `gitea.stump.rocks/stump.wtf/msgbrowse` (the path the
  pipeline's existing single-arch push already uses) and
  `ghcr.io/stump-wtf/msgbrowse` (the mirror org, where the
  `write:packages` PAT can act). The `joestump/...` names in SPEC-0012 and
  #112 are read as these paths.
- **Tags:** `<version>`, `latest` and `edge` on both registries, all three
  assembled registry-side from the same per-arch images, so both registries
  resolve identical digests. `edge` tracks the newest release tag; since
  the train tags every push to `main`, `edge` is always a build of `main`
  (the pipeline's per-push single-arch `latest` push stays as the CI
  convenience tag).
- **Releases on both forges:** the canonical Gitea release carries the
  `CGO_ENABLED=0` server/CLI binaries + `sha256SUMS` for the LAN, and the
  GitHub Release on `stump-wtf/msgbrowse` carries the same assets alongside
  the desktop artifacts `desktop.yml` publishes. Both are create-or-update,
  prerelease (Developer ID signing pending), so neither leg clobbers the
  other.
- **Release notes are derived:** `git log --no-merges` subjects from the
  previous `v*` tag, plus an install section and checksums. Hand-written
  notes were a recurring forgotten step elsewhere in the train; the train's
  rule is no manual steps.
- **The GitHub-side legs are gated on `GHCR_TOKEN`** (one secret for both
  the ghcr push and the Release API; the minting scopes are `repo` +
  `write:packages`, tracked in #545). When unset they fail loudly with
  instructions rather than publishing half a release; the Gitea-side legs
  are complete without it.

Consequences: `.gitea/workflows/release.yml` becomes the single release
definition; `auto-release.yaml` dispatches it per tag the same way it
dispatches `desktop.yml`; the image assembly stage
(`docker/release.Dockerfile`) must stay in sync with the main Dockerfile's
runtime stage.
