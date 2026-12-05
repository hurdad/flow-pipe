# ============================================================
# flow-pipe multi-target image
#
# Targets:
#   - runtime: minimal runtime image
#   - base:    runtime image alias for downstream layering
#   - dev:     SDK image for building custom stages
# ============================================================

# ============================================================
# Stage 1: Build + install flow-pipe runtime & stages
# ============================================================
# Base images are pinned by tag+digest; Dependabot proposes digest bumps.
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS builder

ENV DEBIAN_FRONTEND=noninteractive
ARG FLOWPIPE_ENABLE_OTEL=ON

# ------------------------------------------------------------
# Build dependencies
# ------------------------------------------------------------
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    cmake \
    ninja-build \
    pkg-config \
    git \
    libyaml-cpp-dev \
    libprotobuf-dev \
    protobuf-compiler \
    protobuf-compiler-grpc \
    libgrpc++-dev \
    libcurl4-openssl-dev \
    libspdlog-dev \
    libjemalloc-dev \
    opentelemetry-cpp-dev \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

# ------------------------------------------------------------
# Build workspace
# ------------------------------------------------------------
WORKDIR /build

# Copy source tree
COPY . .

# Optional cap on parallel compile jobs (cmake --build reads this from the
# environment; empty means the generator default). Pass
# --build-arg CMAKE_BUILD_PARALLEL_LEVEL=2 on memory-constrained machines.
ARG CMAKE_BUILD_PARALLEL_LEVEL

# Tests are skipped by default: CI (ci.yml, runtime-images.yaml) builds and
# runs them outside the image. Pass --build-arg RUN_TESTS=true to build and
# run the test suite inside the image build as well.
ARG RUN_TESTS=false

# ------------------------------------------------------------
# Configure
# ------------------------------------------------------------
RUN if [ "$RUN_TESTS" = "true" ]; then BUILD_TESTING=ON; else BUILD_TESTING=OFF; fi && \
    cmake -S . -B build -G Ninja \
      -DCMAKE_BUILD_TYPE=Release \
      -DBUILD_TESTING=${BUILD_TESTING} \
      -DFLOWPIPE_ENABLE_OTEL=${FLOWPIPE_ENABLE_OTEL} \
      -DCMAKE_INSTALL_PREFIX=/opt/flow-pipe

# ------------------------------------------------------------
# Build everything (runtime + in-tree stages)
# ------------------------------------------------------------
RUN cmake --build build

# ------------------------------------------------------------
# Run tests (only when RUN_TESTS=true)
# ------------------------------------------------------------
RUN if [ "$RUN_TESTS" = "true" ]; then ctest --test-dir build --output-on-failure; fi

# ------------------------------------------------------------
# Install runtime, shared libs, headers, plugins
# ------------------------------------------------------------
RUN cmake --install build

# ============================================================
# Stage 2: Minimal runtime image
# ============================================================
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS runtime

ENV DEBIAN_FRONTEND=noninteractive

# ------------------------------------------------------------
# Runtime-only shared library deps
#
# `apt-get upgrade` pulls in Ubuntu security updates published after the
# ubuntu:26.04 base image was built (e.g. util-linux, perl-base), which a
# CVE scan of the shipped image otherwise reports as fixable.
# ------------------------------------------------------------
RUN apt-get update && apt-get upgrade -y --no-install-recommends \
    && apt-get install -y --no-install-recommends \
    libyaml-cpp0.8 \
    libgrpc++1.51t64 \
    libprotobuf32t64 \
    libspdlog1.15 \
    libcurl4t64 \
    libjemalloc2 \
    opentelemetry-cpp \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    # The ubuntu:26.04 rock ships Canonical's pebble service manager, built
    # with its own Go toolchain and owned by no package. Nothing here runs it
    # (the entrypoint is flow_runtime), and scanners flag its Go stdlib.
    && rm -f /usr/bin/pebble

# ------------------------------------------------------------
# Copy installed runtime from builder
# ------------------------------------------------------------
COPY --from=builder /opt/flow-pipe /opt/flow-pipe

# ------------------------------------------------------------
# Environment
# ------------------------------------------------------------
ENV FLOW_PIPE_ROOT=/opt/flow-pipe
# Plugin directory the runtime resolves stage plugin names in.
ENV FLOW_PIPE_PLUGIN_PATH=/opt/flow-pipe/plugins
# Flow specs may only name plugins inside FLOW_PIPE_PLUGIN_PATH, not load an
# arbitrary absolute path (the controller also sets this on runtime pods).
# The flows/ examples and tools/e2e-k3s.sh use plugin type names only.
ENV FLOWPIPE_ALLOW_ABSOLUTE_PLUGIN_PATHS=0
ENV LD_LIBRARY_PATH=/opt/flow-pipe/lib
ENV PATH=/opt/flow-pipe/bin:${PATH}

# ------------------------------------------------------------
# Sanity checks (fail fast)
# ------------------------------------------------------------
RUN test -f /opt/flow-pipe/bin/flow_runtime
RUN test -f /opt/flow-pipe/lib/libflowpipe_runtime.so
RUN ls /opt/flow-pipe/plugins/libstage_*.so

# ------------------------------------------------------------
# Unprivileged user (uid/gid 65532, the distroless "nonroot" ids
# the Helm chart and the controller's pod securityContext expect).
# /opt/flow-pipe stays root-owned and world-readable: the runtime only
# reads its binaries and plugins, never writes them.
# ------------------------------------------------------------
RUN groupadd --system --gid 65532 flowpipe \
    && useradd --system --uid 65532 --gid 65532 --no-create-home \
         --home-dir /nonexistent --shell /usr/sbin/nologin flowpipe \
    && chmod -R a+rX /opt/flow-pipe \
    && su -s /bin/sh flowpipe -c 'test -r /opt/flow-pipe/plugins && ls /opt/flow-pipe/plugins/libstage_*.so >/dev/null'

USER 65532:65532

# ------------------------------------------------------------
# Entrypoint
# ------------------------------------------------------------
ENTRYPOINT ["/opt/flow-pipe/bin/flow_runtime"]

# ============================================================
# Stage 3: Base image
#
# Inherits USER 65532 from runtime. Downstream images that install
# packages should switch to `USER root` for that step and back to
# `USER 65532:65532` afterwards.
# ============================================================
FROM runtime AS base

# ============================================================
# Stage 4: SDK / Dev image
# ============================================================
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS dev

ENV DEBIAN_FRONTEND=noninteractive

# -----------------------------------------------------
# System dependencies
# -----------------------------------------------------
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    cmake \
    ninja-build \
    pkg-config \
    git \
    libyaml-cpp-dev \
    libprotobuf-dev \
    protobuf-compiler \
    protobuf-compiler-grpc \
    libgrpc++-dev \
    libgtest-dev \
    libcurl4-openssl-dev \
    libspdlog-dev \
    libjemalloc-dev \
    opentelemetry-cpp-dev \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

# -----------------------------------------------------
# Workdir
# -----------------------------------------------------
WORKDIR /src

# -----------------------------------------------------
# Copy source
# -----------------------------------------------------
COPY . .

# -----------------------------------------------------
# Install SDK (runtime, libs, headers, plugins)
# -----------------------------------------------------
COPY --from=builder /opt/flow-pipe /opt/flow-pipe

# -----------------------------------------------------
# Sanity checks (fail fast)
# -----------------------------------------------------
# Runtime
RUN test -f /opt/flow-pipe/bin/flow_runtime
RUN test -f /opt/flow-pipe/lib/libflowpipe_runtime.so

# Headers
RUN test -f /opt/flow-pipe/include/flowpipe/stage.h
RUN test -f /opt/flow-pipe/include/flowpipe/plugin.h

# Plugins (examples)
RUN ls /opt/flow-pipe/plugins/libstage_*.so

# -----------------------------------------------------
# Environment (dev + downstream stage builds)
# -----------------------------------------------------
ENV FLOW_PIPE_ROOT=/opt/flow-pipe
ENV CMAKE_PREFIX_PATH=/opt/flow-pipe
ENV LD_LIBRARY_PATH=/opt/flow-pipe/lib
ENV PATH=/opt/flow-pipe/bin:${PATH}
