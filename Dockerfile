# syntax=docker/dockerfile:1

FROM ghcr.io/liry24/voicevox-go:0.4.0-minimal AS voicevox-dist

FROM debian:trixie-slim AS voices-downloader

ENV MMDAGENT_URL="https://downloads.sourceforge.net/project/mmdagent/MMDAgent_Example/MMDAgent_Example-1.8/MMDAgent_Example-1.8.zip"
ENV MMDAGENT_SHA256="f702f2109a07dca103c7b9a5123a25c6dda038f0d7fcc899ff0281d07e873a63"

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    unzip \
  && rm -rf /var/lib/apt/lists/* \
  && set -eux; \
     curl -fsSL --retry 3 "${MMDAGENT_URL}" -o /tmp/mmdagent.zip; \
     echo "${MMDAGENT_SHA256}  /tmp/mmdagent.zip" | sha256sum -c -; \
     mkdir -p /out/voices/mei /out/voices/takumi /out/licenses/mei /out/licenses/takumi /tmp/mmd; \
     unzip -q /tmp/mmdagent.zip \
       "MMDAgent_Example-1.8/Voice/mei/*.htsvoice" \
       "MMDAgent_Example-1.8/Voice/mei/COPYRIGHT.txt" \
       "MMDAgent_Example-1.8/Voice/mei/README.txt" \
       "MMDAgent_Example-1.8/Voice/takumi/*.htsvoice" \
       "MMDAgent_Example-1.8/Voice/takumi/COPYRIGHT.txt" \
       "MMDAgent_Example-1.8/Voice/takumi/README.txt" \
       -d /tmp/mmd; \
     cp /tmp/mmd/MMDAgent_Example-1.8/Voice/mei/*.htsvoice /out/voices/mei/; \
     cp /tmp/mmd/MMDAgent_Example-1.8/Voice/mei/COPYRIGHT.txt /tmp/mmd/MMDAgent_Example-1.8/Voice/mei/README.txt /out/licenses/mei/; \
     cp /tmp/mmd/MMDAgent_Example-1.8/Voice/takumi/*.htsvoice /out/voices/takumi/; \
     cp /tmp/mmd/MMDAgent_Example-1.8/Voice/takumi/COPYRIGHT.txt /tmp/mmd/MMDAgent_Example-1.8/Voice/takumi/README.txt /out/licenses/takumi/; \
     rm -rf /tmp/mmdagent.zip /tmp/mmd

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
      amd64) LIBDAVE_ARCH="X64"; LIBDAVE_SHA256="096e2b4cb64f4c9a5551b954ff717a89db7c5fe94e901860c339dd98d6f2c15d" ;; \
      arm64) LIBDAVE_ARCH="ARM64"; LIBDAVE_SHA256="024bb556da335c884471256bcb30e4871e19b0a63aaaf9eec9898f83d8e5f81c" ;; \
      *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://github.com/discord/libdave/releases/download/${LIBDAVE_VERSION}%2Fcpp/libdave-Linux-${LIBDAVE_ARCH}-boringssl.zip" -o /tmp/libdave.zip; \
    echo "${LIBDAVE_SHA256}  /tmp/libdave.zip" | sha256sum -c -; \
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

RUN sed -i -E 's/^Components: main([[:space:]]*)$/Components: main contrib\1/' /etc/apt/sources.list.d/debian.sources \
  && apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    libopus0 \
    libstdc++6 \
    libjemalloc2 \
    libgomp1 \
    tzdata \
    open-jtalk \
    open-jtalk-mecab-naist-jdic \
    hts-voice-nitech-jp-atr503-m001 \
  && rm -rf /var/lib/apt/lists/* \
  && useradd -r -u 10001 -s /usr/sbin/nologin voicevox \
  && mkdir -p /usr/share/licenses/bots /var/lib/voicevox/models \
  && cp /usr/share/doc/open-jtalk/copyright /usr/share/licenses/bots/open-jtalk-copyright \
  && cp /usr/share/doc/open-jtalk-mecab-naist-jdic/copyright /usr/share/licenses/bots/open-jtalk-mecab-naist-jdic-copyright \
  && cp /usr/share/doc/hts-voice-nitech-jp-atr503-m001/copyright /usr/share/licenses/bots/hts-voice-nitech-jp-atr503-m001-copyright

COPY --from=voices-downloader /out/voices/mei/ /usr/share/hts-voice/mei/
COPY --from=voices-downloader /out/voices/takumi/ /usr/share/hts-voice/takumi/
COPY --from=voices-downloader /out/licenses/ /usr/share/licenses/bots/
COPY --from=voicevox-dist /usr/local/bin/voicevox-go /usr/local/bin/voicevox-go
COPY --from=voicevox-dist /usr/local/lib/libvoicevox_core.so /usr/local/lib/libvoicevox_core.so
COPY --from=voicevox-dist /usr/local/lib/libvoicevox_onnxruntime.so* /usr/local/lib/
COPY --from=voicevox-dist /var/lib/voicevox/models/0.vvm /var/lib/voicevox/models/0.vvm
COPY --from=voicevox-dist /usr/share/licenses/voicevox-go/ /usr/share/licenses/bots/voicevox-go/
COPY THIRD_PARTY_NOTICES.md /usr/share/licenses/bots/THIRD_PARTY_NOTICES.md

COPY --from=builder /out/bots /usr/local/bin/bots
COPY --from=builder /usr/local/lib/libdave.so /usr/local/lib/libdave.so

RUN ldconfig

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/bots"]
