# Built by GoReleaser (dockers_v2): the build context holds the release
# binaries at <os>/<arch>/multica-cnb-adapter. Build locally with
# `make docker`, which runs a GoReleaser snapshot.
FROM busybox:1.37 AS prep
RUN mkdir /data

FROM gcr.io/distroless/static-debian12:nonroot
ARG TARGETPLATFORM
COPY --from=prep --chown=65532:65532 /data /data
COPY $TARGETPLATFORM/multica-cnb-adapter /usr/local/bin/multica-cnb-adapter
ENV ADAPTER_LISTEN_ADDR=:8080 \
    ADAPTER_STATE_DIR=/data
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/multica-cnb-adapter", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/multica-cnb-adapter"]
CMD ["serve"]
