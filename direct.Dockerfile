# syntax=docker/dockerfile:1.7

FROM golang:1.26.12-bookworm AS toolchain

FROM node:22-bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    bash \
    ca-certificates \
    curl \
    default-jre-headless \
    gcc \
    git \
    libc6-dev \
    make \
    perl \
    procps \
    python3 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=toolchain /usr/local/go /usr/local/go
ENV GOTOOLCHAIN=local GOPATH=/go
ENV PATH="${GOPATH}/bin:/usr/local/go/bin:${PATH}"

ENV TLA2TOOLS=/opt/tla2tools.jar
ADD --chmod=0644 --checksum=sha256:936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88 \
    https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar ${TLA2TOOLS}

RUN groupmod --new-name dev node \
    && usermod --login dev --home /home/dev --move-home --shell /bin/bash node \
    && install -d -o dev -g dev /workspace /go /go/bin /go/src

USER dev

WORKDIR /workspace

COPY --chown=dev:dev go.mod go.sum ./
RUN go mod download

COPY --chown=dev:dev . .
RUN --mount=type=cache,id=database-dev-go-build,target=/tmp/go-cache,uid=1000,gid=1000 \
    GOCACHE=/tmp/go-cache make build

EXPOSE 3306 8080

ENTRYPOINT []
CMD ["/bin/bash"]
