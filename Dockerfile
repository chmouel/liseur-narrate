# syntax=docker/dockerfile:1

# FFmpeg is built from source because the packaged one pulls ~400 MB of
# libraries. Only audio decoders plus the raw PCM muxer are kept, and the
# binaries are static, so the runtime image needs no ffmpeg dependencies.
FROM python:3.12-slim-trixie AS ffmpeg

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
        --disable-encoders --enable-encoder=pcm_s16le \
        --disable-muxers --enable-muxer=pcm_s16le \
        --extra-ldflags="-static" \
 && make -j"$(nproc)" ffmpeg ffprobe \
 && strip ffmpeg ffprobe \
 && install -m 0755 ffmpeg ffprobe /usr/local/bin/


FROM python:3.12-slim-trixie AS build

COPY --from=ghcr.io/astral-sh/uv:0.13.15 /uv /usr/local/bin/uv
ENV UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy \
    UV_PYTHON_DOWNLOADS=never

WORKDIR /app
COPY pyproject.toml uv.lock ./
RUN --mount=type=cache,target=/root/.cache/uv \
    uv sync --locked --no-dev --no-install-project \
 && find /app/.venv -type d -name tests -prune -exec rm -rf {} +


FROM python:3.12-slim-trixie

RUN rm -rf /usr/local/lib/python3.12/ensurepip \
        /usr/local/lib/python3.12/site-packages/pip* /usr/local/bin/pip*

COPY --from=ffmpeg /usr/local/bin/ffmpeg /usr/local/bin/ffprobe /usr/local/bin/
COPY --from=build /app/.venv /app/.venv

# Models cached by scripts/setup and server job state both live under $HOME.
ENV HOME=/data \
    XDG_CACHE_HOME=/data/cache \
    PATH=/app/.venv/bin:$PATH \
    LISEUR_SETUP_PARAKEET=1 \
    PYTHONUNBUFFERED=1

RUN apt-get update && apt-get install -y --no-install-recommends curl bzip2 ca-certificates libstdc++6 \
    && rm -rf /var/lib/apt/lists/* && mkdir -p /data/cache \
    && python3 -c "import sherpa_onnx"

# Keep application updates separate from the large inference dependencies.
COPY scripts/setup /usr/local/bin/liseur-transcribe-setup
COPY scripts/container-entrypoint.sh /usr/local/bin/container-entrypoint
RUN --mount=from=build,source=/usr/local/bin/uv,target=/usr/local/bin/uv \
    --mount=type=bind,target=/src \
    UV_PROJECT_ENVIRONMENT=/app/.venv uv sync --project /src --locked --no-dev --no-editable --no-cache \
 && liseur-transcribe serve --help >/dev/null

VOLUME /data

EXPOSE 8765
ENTRYPOINT ["container-entrypoint"]
CMD ["serve", "--port", "8765"]
