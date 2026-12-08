# Built by GoReleaser (dockers_v2): the build context holds the release
# binaries at <os>/<arch>/multica-cnb-adapter. Build locally with
# `make snapshot`.
FROM busybox:1.37 AS prep
RUN mkdir -m 700 /multica-cnb-adapter

FROM gcr.io/distroless/static-debian12:nonroot
ARG TARGETPLATFORM
COPY --from=prep --chown=65532:65532 /multica-cnb-adapter /multica-cnb-adapter
COPY $TARGETPLATFORM/multica-cnb-adapter /usr/local/bin/multica-cnb-adapter
# The adapter's home directory (env file + state.json); mount the host's
# ~/.multica-cnb-adapter here. It sits at the root rather than under
# /home/nonroot (0700) so the container also works under another --user,
# such as the owner of the bind-mounted directory. Deliberately no other
# ADAPTER_* variables here: they would override the env file.
ENV ADAPTER_HOME=/multica-cnb-adapter
VOLUME ["/multica-cnb-adapter"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/multica-cnb-adapter", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/multica-cnb-adapter"]
CMD ["serve"]
