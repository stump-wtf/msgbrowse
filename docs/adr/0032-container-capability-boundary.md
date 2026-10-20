# ADR-0032: Keep the container a serve-only Signal node; export and transcoding stay host-side

- **Status:** Proposed
- **Date:** 2026-10-20
- **Related:**
  - issue #60 — the Docker path was described as if it delivered the full
    product ("Signal and iMessage", HEIC gallery) while the image and compose
    stack support neither.
  - [ADR-0013](0013-pure-go-sqlite-driver.md) — the static, `CGO_ENABLED=0`
    build and the `distroless/static-debian12` runtime this boundary depends on.
  - [ADR-0014](0014-image-transcoding-external-converter.md) — HEIC/TIFF
    transcoding via whatever converter is on `PATH`, degrading to a no-op when
    none is installed.
  - [ADR-0010](0010-security-privacy-posture.md) — the hardening (non-root,
    read-only rootfs, dropped capabilities, single egress) the container keeps.
  - issue #42 (closed) — absolute/out-of-archive attachment paths, the same
    media surface, which is why derivative keys are absolute paths.

## Context and Problem Statement

`README.md` presents msgbrowse as a Signal **and** iMessage (and WhatsApp)
browser. The compose stack shipped next to it supports one thing: a read-only
`signal-export` archive mounted at `/archive`. There is no iMessage or WhatsApp
mount, no `MSGBROWSE_IMESSAGE_ARCHIVE_ROOT` / `MSGBROWSE_WHATSAPP_ARCHIVE_ROOT`
in the service environment, and no `imessage-import` target in the `Makefile`.
The runtime image is `distroless/static-debian12`: no shell, no libc, no package
manager, therefore no `sips` / `magick` / `convert` / `heif-convert`, so per
ADR-0014 the transcode pass is a silent no-op and every HEIC/TIFF attachment
renders as a placeholder tile. Users found out by reading a gallery of grey
squares.

Two fixes were on the table in issue #60, and the issue deliberately left the
choice to whoever implemented it.

## Decision Options Considered

1. **Document the boundary.** State, where people read about Docker, that the
   container serves a Signal archive and does not convert HEIC.
2. **Ship the full path.** Add an iMessage archive mount plus env and Makefile
   target, and bundle a converter in the image so HEIC works in-container.

Option 2 is not a wiring exercise. `distroless/static` cannot run a
dynamically-linked `heif-convert` or ImageMagick, so a converter means either a
libc-bearing base (giving up ADR-0013's static, no-shell image and its minimal
attack surface) or a from-source static build of libheif/libde265 that CI has to
build and keep patched. And the fidelity of that build is not testable in the
image: there is no shell to run a probe in, which is exactly why the converter
was kept external in ADR-0014. The iMessage half has a separate wall: the export
step runs `imessage-exporter`, which needs macOS and Full Disk Access. A Linux
container can serve an iMessage archive someone exported elsewhere, but it can
never produce one.

## Decision

**Take the documentation path (option 1), and record the container as a
serve-and-search node.** Proposed for acceptance in review:

1. The compose stack's contract is: serve one read-only `signal-export` archive,
   with browsing, keyword search, the MCP server, and `embed`/journal against
   your own LLM endpoint. That is what `README.md`, the `docker-compose.yml`
   header, `.env.example`, and `ARCHITECTURE.md` now say.
2. **No iMessage or WhatsApp wiring in compose.** Exporting stays a host-side
   step, because the exporters are macOS/user-trust-bound tools that do not
   belong in a container, and because shipping a mount would imply the export
   story ships too.
3. **No converter in the published image.** The static distroless base stays;
   HEIC/TIFF transcoding remains a host-side `msgbrowse media` run, and the
   container shows labeled placeholder tiles. Since derivatives are keyed by a
   digest of the source file's absolute path, a host run only fills the
   container's cache when the archive is visible at the same absolute path on
   both sides.
4. Docs must never claim a capability the image lacks. A README/docs claim about
   a source or about the media gallery needs a matching statement about whether
   it applies to the container path.

## Consequences

- The Docker path is honest at every point a user meets it, at the cost of
  repeating one sentence in four places (README, install guide, compose header,
  `.env.example`).
- Anyone who wants HEIC in a container builds a local image variant that
  installs a converter, knowingly trading ADR-0013's posture for it; nothing in
  the published image moves.
- `msgbrowse doctor` already reports the missing converter, so the container
  tells the truth when asked, not only in prose.
- The docs' Docker section anchor (`#what-the-container-does-and-does-not-do`)
  becomes a link target from the README, so renaming that heading needs a
  README update.

## Revisit when

- iMessage archives become producible without macOS (upstream `imessage-exporter`
  runs on Linux), which removes the only hard blocker on mounting that source.
- A pure-Go HEIC decoder becomes dependable enough to drop the external
  converter entirely, which would make in-container transcoding a Go change
  rather than a base-image change.
- Container users ask for the gallery often enough to fund the libc base and the
  converter build in CI.
