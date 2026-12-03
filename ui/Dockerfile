# syntax=docker/dockerfile:1.10
# Proba, the Faber web console (ghcr.io/faberops/proba), for linux/amd64 and linux/arm64.
# Stage 1 builds the static bundle. Stage 2 serves it from unprivileged nginx
# (uid 101, port 8080) and proxies /api/v1 to faber-controller.

ARG NODE_VERSION=22
ARG PNPM_VERSION=11.10.0
ARG NGINX_VERSION=1.29

FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS build

ARG PNPM_VERSION

WORKDIR /src

RUN corepack enable && corepack prepare "pnpm@${PNPM_VERSION}" --activate

COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --store-dir=/root/.local/share/pnpm/store

COPY index.html tsconfig.json vite.config.ts ./
COPY public/ ./public/
COPY src/ ./src/
RUN pnpm run build

FROM nginxinc/nginx-unprivileged:${NGINX_VERSION}-alpine

# The entrypoint renders templates/*.template with envsubst into conf.d at start.
ENV FABER_API_UPSTREAM=http://faber:8080 \
    NGINX_ENVSUBST_FILTER=^FABER_

COPY --chmod=0755 nginx/15-faber-resolver.envsh /docker-entrypoint.d/15-faber-resolver.envsh
COPY nginx/security-headers.conf /etc/nginx/snippets/security-headers.conf
COPY nginx/default.conf.template /etc/nginx/templates/default.conf.template
COPY --from=build /src/dist/ /usr/share/nginx/html/

USER 101

EXPOSE 8080
