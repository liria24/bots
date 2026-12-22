# syntax=docker/dockerfile:1

FROM ghcr.io/liry24/voicevox-go:0.5.0-minimal AS voicevox-dist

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

FROM debian:trixie-slim AS chibi-models-downloader

ARG CHIBI_TTS_REV="f1d97065f3bd87586e2af41aef24e9acc8569c95"
ARG CHIBI_TTS_INT8_SHA256="38b778d93e4defa6567f4ecf976be129b7e39ae456b16996d4a2fe670a248b66"
ARG CHIBI_YOMI_REV="d76d99c3c193db5bdd3086cb1723e80fb70749fd"
ARG CHIBI_YOMI_INT8_SHA256="340682bf27f951d72f36e963c93589c1267a05eaee698f82f9c539dc345feebc"
ARG CHIBI_WORDS_SHA256="81fe65501b38d1428b8b23b721163d4cd80a2add9789f30fa1b66f799c0e5c3e"
ARG CHIBI_RUNTIME_REV="2f92f5b1e471a8f871525d7263858e7fcabace5b"
ARG CHIBI_LICENSE_SHA256="36dbd4235ba07efde1f88e70f553403b04a0d964892d21afbcdb28f41bcd3bd8"

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
  && rm -rf /var/lib/apt/lists/* \
  && set -eux; \
     mkdir -p /out/chibi /out/licenses/chibi; \
     curl -fsSL --retry 3 "https://huggingface.co/simulacra-inc/chibi-tts/resolve/${CHIBI_TTS_REV}/chibi-runtime/chibi-tts-int8.gguf" -o /out/chibi/chibi-tts-int8.gguf; \
     echo "${CHIBI_TTS_INT8_SHA256}  /out/chibi/chibi-tts-int8.gguf" | sha256sum -c -; \
     curl -fsSL --retry 3 "https://huggingface.co/simulacra-inc/chibi-yomi/resolve/${CHIBI_YOMI_REV}/chibi-runtime/chibi-yomi-int8.gguf" -o /out/chibi/chibi-yomi-int8.gguf; \
     echo "${CHIBI_YOMI_INT8_SHA256}  /out/chibi/chibi-yomi-int8.gguf" | sha256sum -c -; \
     curl -fsSL --retry 3 "https://huggingface.co/simulacra-inc/chibi-yomi/resolve/${CHIBI_YOMI_REV}/words.tsv" -o /out/chibi/words.tsv; \
     echo "${CHIBI_WORDS_SHA256}  /out/chibi/words.tsv" | sha256sum -c -; \
     curl -fsSL --retry 3 "https://raw.githubusercontent.com/simulacra-inc/chibi-runtime/${CHIBI_RUNTIME_REV}/LICENSE" -o /out/licenses/chibi/LICENSE; \
     echo "${CHIBI_LICENSE_SHA256}  /out/licenses/chibi/LICENSE" | sha256sum -c -

FROM rust:1.100.1-slim-trixie AS chibi-builder

ARG TARGETARCH
ARG CHIBI_AMD64_CPU="x86-64-v3"
ARG CHIBI_RUNTIME_REV="2f92f5b1e471a8f871525d7263858e7fcabace5b"
ARG CHIBI_RUNTIME_SHA256="447c8a5f1daa5958c73895bd03e1a0fb967efac45539ed5e0e5bf13246d8dd2c"

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    ca-certificates \
    curl \
  && rm -rf /var/lib/apt/lists/* \
  && set -eux; \
     curl -fsSL --retry 3 "https://github.com/simulacra-inc/chibi-runtime/archive/${CHIBI_RUNTIME_REV}.tar.gz" -o /tmp/chibi-runtime.tar.gz; \
     echo "${CHIBI_RUNTIME_SHA256}  /tmp/chibi-runtime.tar.gz" | sha256sum -c -; \
     mkdir -p /build/chibi-runtime; \
     tar -xzf /tmp/chibi-runtime.tar.gz --strip-components=1 -C /build/chibi-runtime; \
     rm -f /tmp/chibi-runtime.tar.gz

COPY csrc/chibi-capi /build/chibi-runtime/crates/capi

RUN set -eux; \
    cd /build/chibi-runtime; \
    if [ "${TARGETARCH}" = "amd64" ]; then \
      export RUSTFLAGS="-C target-cpu=${CHIBI_AMD64_CPU}"; \
    fi; \
    cargo test -p chibi-capi; \
    cargo build --release -p chibi-capi; \
    mkdir -p /out/lib/pkgconfig /out/include; \
    cp target/release/libchibi_tts_c.a /out/lib/libchibi_tts_c.a; \
    cp crates/capi/include/chibi_tts.h /out/include/chibi_tts.h; \
    printf '%s\n' \
      'prefix=/usr/local' \
      'exec_prefix=${prefix}' \
      'libdir=${exec_prefix}/lib' \
      'includedir=${prefix}/include' \
      '' \
      'Name: chibi_tts' \
      'Description: Static C ABI bridge for chibi-tts and chibi-yomi' \
      'Version: 0.2.0' \
      'Libs: -L${libdir} -lchibi_tts_c -lm -ldl -lpthread' \
      'Cflags: -I${includedir}' \
      > /out/lib/pkgconfig/chibi_tts.pc

FROM debian:trixie-slim AS openjtalk-builder

ARG OPEN_JTALK_REV="462fc38e7520aa89e4d32b2611749208528c901e"
ARG OPEN_JTALK_SHA256="c2d9c5e83d8ae7c9f8564f73224523a70bab3e10aa808f60609a6ed59d3f9db3"

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    cmake \
    ca-certificates \
    curl \
  && rm -rf /var/lib/apt/lists/* \
  && set -eux; \
     curl -fsSL --retry 3 "https://github.com/r9y9/open_jtalk/archive/${OPEN_JTALK_REV}.tar.gz" -o /tmp/open_jtalk.tar.gz; \
     echo "${OPEN_JTALK_SHA256}  /tmp/open_jtalk.tar.gz" | sha256sum -c -; \
     mkdir -p /build/open_jtalk; \
     tar -xzf /tmp/open_jtalk.tar.gz --strip-components=1 -C /build/open_jtalk; \
     rm -f /tmp/open_jtalk.tar.gz; \
     cmake -S /build/open_jtalk/src -B /build/open_jtalk/build \
       -DCMAKE_BUILD_TYPE=Release \
       -DBUILD_SHARED_LIBS=OFF \
       -DBUILD_PROGRAMS=OFF \
       -DCMAKE_INSTALL_PREFIX=/out; \
     cmake --build /build/open_jtalk/build --parallel; \
     cmake --install /build/open_jtalk/build; \
     test -f /out/lib/libopenjtalk.a; \
     mkdir -p /out/lib/pkgconfig; \
     printf '%s\n' \
       'prefix=/usr/local' \
       'exec_prefix=${prefix}' \
       'libdir=${exec_prefix}/lib' \
       'includedir=${exec_prefix}/include/openjtalk' \
       '' \
       'Name: openjtalk' \
       'Description: Static Open JTalk Japanese text analysis library' \
       'Version: 1.11' \
       'Libs: -L${libdir} -lopenjtalk -lHTSEngine -lstdc++ -lm' \
       'Cflags: -I${includedir}' \
       > /out/lib/pkgconfig/openjtalk.pc

FROM golang:1.27.5-trixie AS builder

ARG TARGETARCH
ARG LIBDAVE_VERSION=v1.3.0

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    pkg-config \
    libopus-dev \
    libhtsengine-dev \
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

COPY --from=chibi-builder /out/lib/libchibi_tts_c.a /usr/local/lib/libchibi_tts_c.a
COPY --from=chibi-builder /out/include/chibi_tts.h /usr/local/include/chibi_tts.h
COPY --from=chibi-builder /out/lib/pkgconfig/chibi_tts.pc /usr/local/lib/pkgconfig/chibi_tts.pc
COPY --from=openjtalk-builder /out/lib/libopenjtalk.a /usr/local/lib/libopenjtalk.a
COPY --from=openjtalk-builder /out/include/openjtalk /usr/local/include/openjtalk
COPY --from=openjtalk-builder /out/lib/pkgconfig/openjtalk.pc /usr/local/lib/pkgconfig/openjtalk.pc
COPY --from=chibi-models-downloader /out/chibi/ /var/lib/chibi/

ENV PKG_CONFIG_PATH=/usr/local/lib/pkgconfig

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/bots ./cmd/bots \
 && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/ojt-worker ./cmd/ojt-worker

FROM debian:trixie-slim AS runtime

RUN sed -i -E 's/^Components: main([[:space:]]*)$/Components: main contrib\1/' /etc/apt/sources.list.d/debian.sources \
  && apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    libopus0 \
    libhtsengine1 \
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
COPY --from=chibi-models-downloader /out/chibi/ /var/lib/chibi/
COPY --from=chibi-models-downloader /out/licenses/chibi/ /usr/share/licenses/bots/chibi/
COPY --from=voicevox-dist /usr/local/bin/voicevox-go /usr/local/bin/voicevox-go
COPY --from=voicevox-dist /usr/local/lib/libvoicevox_core.so /usr/local/lib/libvoicevox_core.so
COPY --from=voicevox-dist /usr/local/lib/libvoicevox_onnxruntime.so* /usr/local/lib/
COPY --from=voicevox-dist /var/lib/voicevox/models/0.vvm /var/lib/voicevox/models/0.vvm
COPY --from=voicevox-dist /usr/share/licenses/voicevox-go/ /usr/share/licenses/bots/voicevox-go/
COPY THIRD_PARTY_NOTICES.md /usr/share/licenses/bots/THIRD_PARTY_NOTICES.md

COPY --from=builder /out/bots /usr/local/bin/bots
COPY --from=builder /out/ojt-worker /usr/local/bin/ojt-worker
COPY --from=builder /usr/local/lib/libdave.so /usr/local/lib/libdave.so

RUN ldconfig

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/bots"]
