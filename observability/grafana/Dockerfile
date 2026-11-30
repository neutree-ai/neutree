# syntax=docker/dockerfile:1.7

FROM --platform=$BUILDPLATFORM node:22.14.0-bookworm@sha256:e5ddf893cc6aeab0e5126e4edae35aa43893e2836d1d246140167ccc2616f5d7 AS frontend

WORKDIR /src/grafana
ENV NODE_OPTIONS=--max_old_space_size=8000
ENV NX_DAEMON=false

# Keep the frontend on the same source revision as the unmodified server image.
ADD --checksum=sha256:536e6eece9f2fc82efbb86f851a223c889c32db7d99ab6f6244e62805699cdd2 \
    https://github.com/grafana/grafana/archive/4b398c13119969693a9bdff1a3efd45b8f1b0612.tar.gz /tmp/grafana.tar.gz
RUN tar -xzf /tmp/grafana.tar.gz --strip-components=1 && rm /tmp/grafana.tar.gz

COPY patches/0001-preserve-query-transport-errors.patch /tmp/query-errors.patch
RUN git apply --check /tmp/query-errors.patch && git apply /tmp/query-errors.patch
# Jest and the frontend build do not need Cypress's browser binary.
ENV CYPRESS_INSTALL_BINARY=0
RUN corepack enable && yarn install --immutable
RUN yarn jest packages/grafana-runtime/src/utils/DataSourceWithBackend.test.ts \
    packages/grafana-runtime/src/utils/queryResponse.test.ts --runInBand
RUN yarn build

FROM grafana/grafana:11.5.3@sha256:c319c1539496215b01b5f76294a3d200832322404b91731ca62ca5a9d24cdf7e

LABEL org.opencontainers.image.title="Neutree Grafana" \
    org.opencontainers.image.version="11.5.3-neutree.1" \
    org.opencontainers.image.source="https://github.com/neutree-ai/neutree" \
    neutree.grafana.upstream-revision="4b398c13119969693a9bdff1a3efd45b8f1b0612"

USER root
RUN rm -rf /usr/share/grafana/public/build
COPY --from=frontend --chown=472:0 /src/grafana/public /usr/share/grafana/public
USER 472
