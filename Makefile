# =====================================================
# flow-pipe Makefile
# =====================================================

# -----------------------------------------------------
# Directories
# -----------------------------------------------------

BUILD_DIR        := cmake-build
# Install prefix for `make install`. /opt/flow-pipe matches the Docker images
# and the runtime's default plugin dir (/opt/flow-pipe/plugins); with another
# prefix, export FLOW_PIPE_PLUGIN_PATH=$(PREFIX)/plugins.
PREFIX           ?= /opt/flow-pipe
# flowctl binary built by `make cli`.
FLOWCTL          := $(BUILD_DIR)/bin/flowctl
PROTO_GO_SCRIPT  := tools/gen_go_protos.sh

API_DIR         := api
CONTROLLER_DIR  := controller
CLI_DIR         := cli
RUNTIME_DIR     := runtime

# -----------------------------------------------------
# Tools
# -----------------------------------------------------

CMAKE ?= cmake
GO    ?= go

# -----------------------------------------------------
# Phony targets
# -----------------------------------------------------

.PHONY: \
	all \
	submodules \
	configure \
	proto proto-go proto-cpp \
	runtime \
	api controller cli \
	format fmt \
	lint \
	install \
	clean help

# -----------------------------------------------------
# Default target
# -----------------------------------------------------

all: submodules proto runtime api controller cli

# -----------------------------------------------------
# Help
# -----------------------------------------------------

help:
	@echo "flow-pipe build targets:"
	@echo ""
	@echo "  all           Init submodules, build everything"
	@echo "  proto         Generate Go + C++ protobufs"
	@echo "  runtime       Build C++ runtime"
	@echo "  api           Build Go API"
	@echo "  controller    Build Go controller"
	@echo "  cli           Build flowctl into $(FLOWCTL)"
	@echo "  format | fmt  Format Go and C++ code"
	@echo "  lint          Lint Go code"
	@echo "  install       Install runtime + plugins into PREFIX ($(PREFIX))"
	@echo "  clean         Remove build artifacts"
	@echo ""

# -----------------------------------------------------
# Submodules
# -----------------------------------------------------

submodules:
	@echo "==> Updating git submodules"
	@git submodule update --init --recursive

# -----------------------------------------------------
# CMake configure (one-time)
# -----------------------------------------------------

configure:
	@echo "==> Configuring C++ build"
	@$(CMAKE) -S . -B $(BUILD_DIR) -DCMAKE_INSTALL_PREFIX=$(PREFIX)

# -----------------------------------------------------
# Protobuf
# -----------------------------------------------------

proto: proto-go proto-cpp

proto-go:
	@echo "==> Generating Go protobufs"
	@$(PROTO_GO_SCRIPT)

proto-cpp: configure
	@echo "==> Generating C++ protobufs"
	@$(CMAKE) --build $(BUILD_DIR) --target flowpipe_proto

# -----------------------------------------------------
# Runtime (C++)
# -----------------------------------------------------

runtime: configure
	@echo "==> Building C++ runtime"
	@$(CMAKE) --build $(BUILD_DIR)

install: configure
	@echo "==> Installing C++ runtime"
	@$(CMAKE) --install $(BUILD_DIR) --prefix $(PREFIX)

# -----------------------------------------------------
# Go API
# -----------------------------------------------------

api: proto-go
	@echo "==> Building Flow API"
	@cd $(API_DIR) && $(GO) build ./...

# -----------------------------------------------------
# Go Controller
# -----------------------------------------------------

controller: proto-go
	@echo "==> Building Flow Controller"
	@cd $(CONTROLLER_DIR) && $(GO) build ./...


# -----------------------------------------------------
# Go cli (flowctl)
# -----------------------------------------------------
cli: proto-go
	@echo "==> Building Flow CLI"
	@mkdir -p $(dir $(FLOWCTL))
	@cd $(CLI_DIR) && $(GO) build -o $(abspath $(FLOWCTL)) ./cmd/flowctl
	@echo "    $(FLOWCTL)"


# -----------------------------------------------------
# Formatting
# -----------------------------------------------------

format:
	@echo "==> Formatting Go code"
	@cd $(API_DIR) && gofmt -w .
	@cd $(CONTROLLER_DIR) && gofmt -w .
	@cd $(CLI_DIR) && gofmt -w .

	@echo "==> Formatting C++ code (Google style)"
	@find $(RUNTIME_DIR) \
		\( -name '*.cc' -o -name '*.cpp' -o -name '*.h' -o -name '*.hpp' \) \
		-print \
		| xargs clang-format -i

# Alias
fmt: format

# -----------------------------------------------------
# Linting
# -----------------------------------------------------

lint:
	@echo "==> Linting Go code"
	@cd $(API_DIR) && $(GO) vet ./...
	@cd $(CONTROLLER_DIR) && $(GO) vet ./...

# -----------------------------------------------------
# Clean
# -----------------------------------------------------

clean:
	@echo "==> Cleaning build artifacts"
	@rm -rf $(BUILD_DIR)
