---
title: Release operations
sidebar_position: 3
description: How msgbrowse releases — canonical Gitea, publishing paths, the secrets each leg needs, and the external-contributor reconcile flow.
---

# Release operations

msgbrowse develops on Gitea and publishes to GitHub
([ADR-0019](https://github.com/stump-wtf/msgbrowse/blob/main/docs/adr/0019-gitea-primary-github-publishing.md),
[ADR-0033](https://github.com/stump-wtf/msgbrowse/blob/main/docs/adr/0033-release-publishing-surface.md)).

## Topology

- **Canonical repo:** `gitea.stump.rocks/stump.wtf/msgbrowse`. All pushes
  and merges land here; issues and PRs live here.
- **Public mirror:** `github.com/stump-wtf/msgbrowse`, fed by a Gitea push
  mirror. Never push to it directly.
- **Container images:** `gitea.stump.rocks/stump.wtf/msgbrowse` (LAN pulls
  for StumpCloud) and `ghcr.io/stump-wtf/msgbrowse` (public pulls). A
  release pushes the same manifest to both — the digests match.
- **Releases:** a Gitea release on the canonical repo and a GitHub Release
  on the mirror, both carrying the `CGO_ENABLED=0` server/CLI binaries
  (darwin/linux × amd64/arm64) and `sha256SUMS`. The GitHub Release also
  carries the desktop artifacts the Homebrew cask pins.

## The release process

There is no manual tagging step. Every merge to `main` runs
`.gitea/workflows/auto-release.yaml`, which cuts the next patch tag
(`vX.Y.Z`), mirrors it to GitHub, and dispatches both release builds:

- `desktop.yml` (GitHub) builds and publishes the desktop artifacts;
- `release.yml` (Gitea) cross-compiles the server/CLI binaries, builds
  multi-arch images (`linux/amd64` + `linux/arm64`) tagged
  `<version>`, `latest` and `edge`, and creates or updates the release on
  both forges with binaries and derived release notes.

Minor and major bumps stay manual: `git tag vX.Y.0 && git push origin
vX.Y.0` on the canonical repo fires `release.yml` directly.

## Secrets and their scopes

| Secret | Where | Scope | Used by |
| --- | --- | --- | --- |
| `TAP_PUSH_TOKEN` | Gitea Actions secret | Gitea PAT, `write:repository` | tag pushes, dispatching `release.yml` |
| `GH_MIRROR_TOKEN` | Gitea Actions secret | GitHub PAT, `contents:write` on `stump-wtf/msgbrowse` | mirror tag pushes, desktop dispatch |
| `REGISTRY_TOKEN` | stump.wtf org secret | Gitea PAT, `write:package` | container pushes to the Gitea registry |
| `GHCR_TOKEN` | Gitea Actions secret | GitHub PAT, `repo` + `write:packages` | ghcr.io pushes + GitHub Release API |

`GHCR_TOKEN` is the one owner-only step and is **not yet provisioned**
(issue #545 on the Gitea tracker):
until it exists, the ghcr.io and GitHub Release legs fail with minting
instructions and the Gitea-side legs publish normally. When the PAT
expires: mint a replacement with the same two scopes, update the
`GHCR_TOKEN` Actions secret, and update the mirror credential
(`GH_MIRROR_TOKEN`) if its expiry shares a cohort. No secret ever
appears in a workflow file or log.

## External contributors on GitHub

External PRs open on the public mirror, where a maintainer can comment
but a Gitea-side check cannot see them. To land one: fetch its branch,
push it to the canonical repo, open a Gitea PR against it (checks fire
there), merge on Gitea, and let the mirror carry the result back.
