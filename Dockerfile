FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS upstream

ARG TAILSCALE_VERSION
ARG TAILSCALE_REVISION
ENV GOTOOLCHAIN=auto

WORKDIR /src
RUN set -eu; \
    printf '%s\n' "$TAILSCALE_VERSION" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; \
    git init -q; \
    git fetch --depth=1 https://github.com/tailscale/tailscale.git \
        "refs/tags/${TAILSCALE_VERSION}:refs/tags/${TAILSCALE_VERSION}"; \
    git -c advice.detachedHead=false checkout --detach "$TAILSCALE_VERSION"; \
    if [ -n "$TAILSCALE_REVISION" ]; then \
        test "$(git rev-parse HEAD)" = "$TAILSCALE_REVISION"; \
    fi

FROM upstream AS build
ARG TARGETOS TARGETARCH
COPY LICENSE /out/licenses/Pectics.txt
COPY scripts/collect-notices.sh /usr/local/bin/collect-notices
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    export CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH"; \
    ./build_dist.sh --strip -mod=readonly -o /out/derper ./cmd/derper; \
    mkdir /out/state; \
    bash /usr/local/bin/collect-notices /out/licenses

FROM upstream AS build-tests
ARG TARGETOS TARGETARCH
COPY tests/derper_test.go /tests/derper_test.go
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
        go test -mod=readonly -trimpath -c -o /derper-tests /tests/derper_test.go

FROM scratch AS tests
COPY --from=build-tests /derper-tests /derper-tests

FROM scratch AS runtime
ARG TAILSCALE_VERSION
ARG TAILSCALE_REVISION
ARG BUILD_REVISION
LABEL org.opencontainers.image.title="derper" \
      org.opencontainers.image.description="Container distribution of Tailscale's DERP server" \
      org.opencontainers.image.source="https://github.com/Pectics/derper" \
      org.opencontainers.image.revision="$BUILD_REVISION" \
      org.opencontainers.image.version="$TAILSCALE_VERSION" \
      io.github.pectics.derper.upstream.source="https://github.com/tailscale/tailscale/tree/$TAILSCALE_VERSION" \
      io.github.pectics.derper.upstream.revision="$TAILSCALE_REVISION"

COPY --from=build /out/derper /usr/local/bin/derper
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/licenses/ /usr/share/licenses/derper/
COPY --from=build --chown=65532:65532 /out/state /var/lib/derper

ENV HOME=/var/lib/derper
USER 65532:65532
EXPOSE 80/tcp 443/tcp 3478/udp
ENTRYPOINT ["/usr/local/bin/derper"]
