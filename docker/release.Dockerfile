# syntax=docker/dockerfile:1

# Multi-arch release assembly. The Go binary is cross-compiled by the
# workflow (CGO_ENABLED=0, pure-Go driver, so no C toolchain per arch),
# and this file only assembles it onto the same distroless base the main
# Dockerfile uses. There is deliberately NO RUN step: a COPY-only build
# never executes a foreign-arch binary, so the multi-arch push needs no
# QEMU/binfmt registration on the runner.
#
# Keep the runtime configuration in sync with the runtime stage of the
# main Dockerfile; both must ship the same user, env and entrypoint.

ARG ARCH=amd64
FROM --platform=linux/${ARCH} gcr.io/distroless/static-debian12:nonroot
# ARGs before FROM are visible only in the FROM line itself; re-declaring
# makes ${ARCH} usable in the COPY instructions below.
ARG ARCH=amd64

COPY imagectx/linux/${ARCH}/msgbrowse /usr/local/bin/msgbrowse

# /data is the writable app-data dir owned by the non-root user (uid 65532
# in distroless static), matching the main Dockerfile: a fresh named volume
# mounted here inherits this ownership, so the SQLite database can be
# created. The directory carries a .gitkeep because git cannot store empty
# directories and a COPY-only build cannot mkdir.
COPY --chown=65532:65532 imagectx/data /data

ENV MSGBROWSE_DATA_DIR=/data \
    MSGBROWSE_ARCHIVE_ROOT=/archive \
    MSGBROWSE_LISTEN_ADDR=0.0.0.0:8787

EXPOSE 8787

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/msgbrowse"]
CMD ["serve"]
