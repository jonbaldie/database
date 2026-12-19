# syntax=docker/dockerfile:1.7

FROM golang:1.26.12-bookworm AS toolchain

FROM node:22-bookworm-slim AS node

FROM eclipse-temurin:17-jre-jammy AS jre

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    bash \
    ca-certificates \
    curl \
    gcc \
    git \
    libc6-dev \
    libfontconfig1 \
    libstdc++6 \
    make \
    perl \
    procps \
    python3 \
    zlib1g \
    && rm -rf /var/lib/apt/lists/*

ENV JAVA_HOME=/opt/java/openjdk
COPY --from=jre /opt/java/openjdk ${JAVA_HOME}

COPY --from=node /usr/local/bin/node /usr/local/bin/
COPY --from=node /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx

COPY --from=toolchain /usr/local/go /usr/local/go
ENV GOTOOLCHAIN=local GOPATH=/go
ENV PATH="${GOPATH}/bin:/usr/local/go/bin:${JAVA_HOME}/bin:${PATH}"

ENV TLA2TOOLS=/opt/tla2tools.jar
ADD --chmod=0644 --checksum=sha256:936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88 \
    https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar ${TLA2TOOLS}

RUN useradd --create-home --shell /bin/bash dev \
    && install -d -o dev -g dev /workspace /go /go/bin /go/src

USER dev

WORKDIR /workspace

COPY --chown=dev:dev go.mod go.sum ./
RUN go mod download

COPY --chown=dev:dev . .
RUN --mount=type=cache,id=database-dev-go-build,target=/tmp/go-cache,uid=1000,gid=1000 \
    GOCACHE=/tmp/go-cache make build

EXPOSE 3306 8080

CMD ["/bin/bash"]
