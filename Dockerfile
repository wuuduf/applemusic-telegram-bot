ARG GOVERSION=1.26.12

FROM --platform=$BUILDPLATFORM golang:${GOVERSION}-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /app
RUN --mount=type=cache,target=/go/pkg/mod/ \
    --mount=type=bind,target=. \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /bin/apple-music-dl . && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /bin/mp4decrypt-fallback ./cmd/mp4decrypt-fallback

# ✅ mp4decrypt 下载放在独立阶段，curl/unzip 不进入运行镜像：
#   - amd64/x86_64: 使用 Bento4 官方二进制
#   - arm64 及其他架构: 留空，运行镜像里回退到内置 Go 版 fallback
FROM --platform=$BUILDPLATFORM alpine:3.25 AS bento4
ARG TARGETARCH
ARG BENTO4_VERSION=1-6-0-641
# SHA-256 of Bento4-SDK-${BENTO4_VERSION}.x86_64-unknown-linux.zip. Change it
# together with BENTO4_VERSION; the build stops if the download differs.
ARG BENTO4_SHA256=d48dc6b164941212e5614237b4d9aeff81d4d111ee8b1508892764078a0870e8
RUN set -eux; \
    mkdir -p /out; \
    if [ "${TARGETARCH}" = "amd64" ]; then \
      apk add --no-cache curl unzip; \
      curl -fsSL "https://www.bok.net/Bento4/binaries/Bento4-SDK-${BENTO4_VERSION}.x86_64-unknown-linux.zip" -o /tmp/bento4.zip; \
      actual="$(sha256sum /tmp/bento4.zip | cut -d' ' -f1)"; \
      if [ "${actual}" != "${BENTO4_SHA256}" ]; then \
        echo "Bento4 download checksum mismatch: expected '${BENTO4_SHA256}', got '${actual}'" >&2; \
        exit 1; \
      fi; \
      unzip -j /tmp/bento4.zip "*/bin/mp4decrypt" -d /out; \
      chmod +x /out/mp4decrypt; \
      rm -f /tmp/bento4.zip; \
    fi

FROM ubuntu:24.04
ENV DEBIAN_FRONTEND=noninteractive

# ✅ 安装依赖：ffmpeg + ca证书 + MP4Box(gpac)
RUN apt-get -o Acquire::Retries=5 update && \
    apt-get -o Acquire::Retries=5 install -y --no-install-recommends \
    ffmpeg \
    ca-certificates \
    gpac \
    && update-ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /bin/apple-music-dl /usr/local/bin/apple-music-dl
COPY --from=builder /bin/mp4decrypt-fallback /usr/local/bin/mp4decrypt-fallback
COPY --from=bento4 /out/ /usr/local/bin/
RUN if [ ! -x /usr/local/bin/mp4decrypt ]; then \
      ln -sf /usr/local/bin/mp4decrypt-fallback /usr/local/bin/mp4decrypt; \
    fi

# ✅ 以普通用户运行（不再使用 root）。UID/GID 默认 1000，可用构建参数改成
#    宿主机上拥有 ./downloads 和 ./bot-runtime 的用户（`id -u` / `id -g`）。
ARG APP_UID=1000
ARG APP_GID=1000
# 基础镜像自带 UID/GID 1000 的 ubuntu 用户，先删掉；GID 已存在时（例如 macOS 的 20）直接沿用。
RUN if getent passwd ubuntu >/dev/null; then userdel --remove ubuntu 2>/dev/null; fi \
    && { getent group "${APP_GID}" >/dev/null || groupadd --gid "${APP_GID}" app; } \
    && useradd --uid "${APP_UID}" --gid "${APP_GID}" --no-create-home --home-dir /app --shell /usr/sbin/nologin app

WORKDIR /app
COPY config.example.yaml ./config.yaml
RUN echo 'alac-save-folder: "/downloads/ALAC"' >> config.yaml \
    && echo 'atmos-save-folder: "/downloads/Atmos"' >> config.yaml \
    && echo 'aac-save-folder: "/downloads/AAC"' >> config.yaml \
    && mkdir -p /app/runtime /downloads \
    && chown "${APP_UID}:${APP_GID}" /app /app/runtime /downloads

USER ${APP_UID}:${APP_GID}
ENTRYPOINT ["/usr/local/bin/apple-music-dl"]
