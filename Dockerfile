# syntax=docker/dockerfile:1

# Minimal static FFmpeg/ffprobe (audio decoding and AAC audiobook export).
FROM debian:trixie-slim AS ffmpeg

ARG FFMPEG_VERSION=7.1
ARG FFMPEG_SHA256=40973d44970dbc83ef302b0609f2e74982be2d85916dd2ee7472d30678a7abe6

RUN apt-get update \
 && apt-get install -y --no-install-recommends build-essential nasm zlib1g-dev \
        ca-certificates curl xz-utils \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /src
RUN curl -fsSL "https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz" -o ffmpeg.tar.xz \
 && echo "${FFMPEG_SHA256}  ffmpeg.tar.xz" | sha256sum --check \
 && tar -xf ffmpeg.tar.xz

WORKDIR /src/ffmpeg-${FFMPEG_VERSION}
RUN ./configure \
        --disable-autodetect --disable-network --disable-doc --disable-debug \
        --disable-shared --enable-static --disable-programs \
        --enable-ffmpeg --enable-ffprobe --disable-ffplay \
        --disable-hwaccels --disable-vulkan --disable-iconv --disable-devices \
        --enable-zlib \
        --disable-encoders --enable-encoder=pcm_s16le,aac \
        --disable-muxers --enable-muxer=pcm_s16le,mp4 \
        --extra-ldflags="-static" \
 && make -j"$(nproc)" ffmpeg ffprobe \
 && strip ffmpeg ffprobe \
 && install -m 0755 ffmpeg ffprobe /usr/local/bin/


# Build the native Go server (cgo enabled for onnxruntime_go dlopen/C API).
FROM golang:1.26-trixie AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/liseur-narrate ./cmd/liseur-narrate


# Runtime image: Go binary + ONNX Runtime shared library + static FFmpeg/ffprobe.
# No Python runtime. No Node.js runtime.
FROM debian:trixie-slim

ARG TARGETARCH
ARG ORT_VERSION=1.32.0

RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl libstdc++6 libgomp1 \
 && rm -rf /var/lib/apt/lists/*

RUN case "${TARGETARCH}" in \
        amd64) ORT_ARCH="x64" ;; \
        arm64) ORT_ARCH="aarch64" ;; \
        *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && curl -fsSL "https://github.com/microsoft/onnxruntime/releases/download/v${ORT_VERSION}/onnxruntime-linux-${ORT_ARCH}-${ORT_VERSION}.tgz" -o /tmp/ort.tgz \
 && tar -xzf /tmp/ort.tgz -C /tmp \
 && cp -a "/tmp/onnxruntime-linux-${ORT_ARCH}-${ORT_VERSION}/lib"/libonnxruntime.so* /usr/local/lib/ \
 && rm -rf /tmp/ort.tgz "/tmp/onnxruntime-linux-${ORT_ARCH}-${ORT_VERSION}" \
 && ldconfig

COPY --from=ffmpeg /usr/local/bin/ffmpeg /usr/local/bin/ffprobe /usr/local/bin/
COPY --from=builder /out/liseur-narrate /usr/local/bin/liseur-narrate
COPY scripts/setup /usr/local/bin/liseur-narrate-setup
COPY scripts/container-entrypoint.sh /usr/local/bin/container-entrypoint

RUN chmod 0755 /usr/local/bin/liseur-narrate /usr/local/bin/liseur-narrate-setup /usr/local/bin/container-entrypoint \
 && mkdir -p /data/cache /data/jobs

ENV HOME=/data \
    XDG_CACHE_HOME=/data/cache \
    XDG_DATA_HOME=/data \
    LISEUR_ORT_LIB=/usr/local/lib/libonnxruntime.so \
    LISEUR_ALLOW_DOWNLOAD=1

VOLUME ["/data"]

EXPOSE 8765
ENTRYPOINT ["container-entrypoint"]
CMD ["serve", "--bind", "0.0.0.0", "--port", "8765"]
