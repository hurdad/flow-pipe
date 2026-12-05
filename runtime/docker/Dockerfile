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
FROM ubuntu:26.04 AS builder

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

# ------------------------------------------------------------
# Configure
# ------------------------------------------------------------
RUN cmake -S . -B build -G Ninja \
      -DCMAKE_BUILD_TYPE=Release \
      -DBUILD_TESTING=ON \
      -DFLOWPIPE_ENABLE_OTEL=${FLOWPIPE_ENABLE_OTEL} \
      -DCMAKE_INSTALL_PREFIX=/opt/flow-pipe

# ------------------------------------------------------------
# Build everything (runtime + in-tree stages)
# ------------------------------------------------------------
RUN cmake --build build

# ------------------------------------------------------------
# Run tests
# ------------------------------------------------------------
RUN ctest --test-dir build --output-on-failure

# ------------------------------------------------------------
# Install runtime, shared libs, headers, plugins
# ------------------------------------------------------------
RUN cmake --install build

# ============================================================
# Stage 2: Minimal runtime image
# ============================================================
FROM ubuntu:26.04 AS runtime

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
ENV FLOW_PIPE_PLUGIN_PATH=/opt/flow-pipe/plugins
ENV LD_LIBRARY_PATH=/opt/flow-pipe/lib
ENV PATH=/opt/flow-pipe/bin:${PATH}

# ------------------------------------------------------------
# Sanity checks (fail fast)
# ------------------------------------------------------------
RUN test -f /opt/flow-pipe/bin/flow_runtime
RUN test -f /opt/flow-pipe/lib/libflowpipe_runtime.so
RUN ls /opt/flow-pipe/plugins/libstage_*.so

# ------------------------------------------------------------
# Entrypoint
# ------------------------------------------------------------
ENTRYPOINT ["/opt/flow-pipe/bin/flow_runtime"]

# ============================================================
# Stage 3: Base image
# ============================================================
FROM runtime AS base

# ============================================================
# Stage 4: SDK / Dev image
# ============================================================
FROM ubuntu:26.04 AS dev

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
