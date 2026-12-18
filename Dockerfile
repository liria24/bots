# syntax=docker/dockerfile:1

FROM golang:1.27-trixie AS builder

ARG TARGETARCH
ARG LIBDAVE_VERSION=v1.3.0

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    pkg-config \
    libopus-dev \
    curl \
    unzip \
    ca-certificates \
  && rm -rf /var/lib/apt/lists/*

# Install official Discord libdave C++ shared library & header matching godave/libdave v1.3.0 support.
RUN set -eux; \
    case "${TARGETARCH}" in \
      amd64) LIBDAVE_ARCH="X64" ;; \
      arm64) LIBDAVE_ARCH="ARM64" ;; \
      *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://github.com/discord/libdave/releases/download/${LIBDAVE_VERSION}%2Fcpp/libdave-Linux-${LIBDAVE_ARCH}-boringssl.zip" -o /tmp/libdave.zip; \
    mkdir -p /usr/local/include /usr/local/lib/pkgconfig; \
    unzip -j -o /tmp/libdave.zip "include/dave/dave.h" -d /usr/local/include; \
    unzip -j -o /tmp/libdave.zip "lib/libdave.so" -d /usr/local/lib; \
    rm -f /tmp/libdave.zip; \
    printf '%s\n' \
      'prefix=/usr/local' \
      'exec_prefix=${prefix}' \
      'libdir=${exec_prefix}/lib' \
      'includedir=${prefix}/include' \
      '' \
      'Name: dave' \
      'Description: Discord Audio & Video End-to-End Encryption (DAVE) Protocol' \
      "Version: ${LIBDAVE_VERSION}" \
      'Libs: -L${libdir} -ldave -Wl,-rpath,${libdir}' \
      'Cflags: -I${includedir}' \
      > /usr/local/lib/pkgconfig/dave.pc

ENV PKG_CONFIG_PATH=/usr/local/lib/pkgconfig

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/bots ./cmd/bots

FROM debian:trixie-slim AS runtime

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    libopus0 \
    libstdc++6 \
    tzdata \
  && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/bots /usr/local/bin/bots
COPY --from=builder /usr/local/lib/libdave.so /usr/local/lib/libdave.so

RUN ldconfig

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/bots"]
