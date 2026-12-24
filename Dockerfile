# syntax=docker/dockerfile:1
#
# 两种出镜像方式，共用同一个 runtime 基础层（工具链）：
#
# ① 默认（最后一个 stage `prebuilt`，CI 用）：不在镜像里编译，放入**预编译好的
#    Linux 单二进制**。二进制由 CI 的 binaries job 交叉编译（纯 Go、无 QEMU），按目标
#    架构放在构建上下文的 dist/<TARGETARCH>/artex。这样多架构构建时 arm64 只需模拟
#    apt 层，不再模拟 Vite/Go 编译，速度快得多。手动准备二进制：
#      cd web && npm run build:static && cd ..
#      mkdir -p server/webui/dist && cp -R web/out/. server/webui/dist/
#      CGO_ENABLED=0 GOARCH=amd64 go build -tags embedui -o dist/amd64/artex ./cmd/artex
#      docker build -t artex:local .
#
# ② `--target source`（docker-compose.yml 用）：在镜像里从源码编译前端与 Go，
#    宿主机只需要 docker，不依赖任何第三方预构建镜像：
#      docker build --target source -t artex:local .
#    BuildKit 只构建目标 stage 依赖的部分，① 不会触发这里的 web/go 编译 stage。

# ── 源码编译：前端静态导出 ─────────────────────────
FROM node:26.15.0-bookworm-slim AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build:static

# ── 源码编译：内嵌前端的 Go 单二进制 ────────────────
FROM golang:1.27.5-bookworm AS gobuild
# .dockerignore 排除了 .git，镜像内拿不到 git describe，版本号由构建参数传入。
# 缺省 dev：页面一键更新会对 dev 构建禁用，Docker 部署本就应通过重建镜像升级。
ARG ARTEX_VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/out ./server/webui/dist
RUN CGO_ENABLED=0 go build -tags embedui -trimpath \
      -ldflags "-s -w -buildid= -X main.version=${ARTEX_VERSION#v}" \
      -o /out/artex ./cmd/artex

# ── 运行时基础层（两种方式共用）─────────────────────
FROM python:3.12-slim-bookworm AS runtime
# 常用工具：ripgrep / curl / vim + recon 常备件 + 系统 Chromium（供 StealthCDP 驱动）。
# Node 从 NodeSource 装 26.x：stealthcdp 要求 Node.js >=26.15.0。
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ripgrep curl wget vim git jq unzip chromium \
      dnsutils iputils-ping netcat-openbsd inetutils-telnet whois nmap \
    && curl -fsSL https://deb.nodesource.com/setup_26.x | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*
# 容器内 Chromium 轻量包装：仅在容器 root 下追加 --no-sandbox，仅在开启 ARTEX MITM
# 流量录制（NODE_EXTRA_CA_CERTS 非空）时忽略自签名代理证书错误；使用 exec 透明保留
# StealthCDP pipe 传输所需的 fd 3/4。
RUN printf '%s\n' \
      '#!/bin/sh' \
      'extra=""' \
      'if [ "$(id -u)" = "0" ]; then extra="$extra --no-sandbox"; fi' \
      'if [ -n "${NODE_EXTRA_CA_CERTS:-}" ]; then extra="$extra --ignore-certificate-errors"; fi' \
      'exec /usr/bin/chromium $extra "$@"' \
      > /usr/local/bin/artex-chromium \
    && chmod +x /usr/local/bin/artex-chromium
ENV CHROME_PATH=/usr/local/bin/artex-chromium
# 预装 StealthCDP（全局提供 stealthcdp / stealthcdp-mcp 意图拆分 MCP 服务与三层零 Token CLI），
# 运行时直接命中全局二进制，不再联网下载。
RUN npm install -g stealthcdp@0.7.0 \
    && stealthcdp --help >/dev/null
WORKDIR /app
# 守护启动脚本：进程退出后按退出码决定是否重新拉起，页面一键更新靠它完成换装。
# 它同时负责把 SIGTERM 转发给 artex —— docker stop 只把信号发给 PID 1，
# 不转发的话 artex 收不到、做不了优雅关闭，10 秒后被 SIGKILL 硬杀。
COPY start.sh /app/start.sh
RUN sed -i 's/\r$//' /app/start.sh && chmod +x /app/start.sh
COPY skills/ /app/skills/
COPY tools/ /app/tools/
# data/（SQLite + jwt.key）持久化点
VOLUME ["/app/data"]
EXPOSE 8787 8788
ENTRYPOINT ["/app/start.sh"]
CMD ["-addr", ":8787", "-proxy", ":8788"]

# ── ② 源码编译出的二进制 ────────────────────────────
FROM runtime AS source
COPY --from=gobuild /out/artex /app/artex
RUN chmod +x /app/artex /app/start.sh

# ── ① 预编译二进制（默认 stage，保持在最后）──────────
FROM runtime AS prebuilt
ARG TARGETARCH
# 预编译好的对应架构二进制（dist/amd64/artex 或 dist/arm64/artex）
COPY dist/${TARGETARCH}/artex /app/artex
RUN chmod +x /app/artex /app/start.sh
