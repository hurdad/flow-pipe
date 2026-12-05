# --------------------------------------------------
# Build stage
# --------------------------------------------------
# Base images are pinned by tag+digest; Dependabot (.github/dependabot.yml)
# proposes digest bumps.
FROM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build

WORKDIR /src

RUN apk add --no-cache git

# --------------------------------------------------
# Copy ROOT go.mod (required for replace ../)
# --------------------------------------------------
COPY go.mod ./go.mod

# --------------------------------------------------
# Copy Controller module files
# --------------------------------------------------
COPY controller/go.mod controller/go.sum ./controller/

# --------------------------------------------------
# Download deps (replace ../ now works)
# --------------------------------------------------
RUN cd controller && go mod download

# --------------------------------------------------
# Copy source
# --------------------------------------------------
COPY gen ./gen
COPY pkg ./pkg
COPY controller ./controller

# --------------------------------------------------
# Optional tests (CI runs them outside the image build;
# pass --build-arg RUN_TESTS=true to run them here too)
# --------------------------------------------------
ARG RUN_TESTS=false
RUN if [ "$RUN_TESTS" = "true" ]; then cd controller && CGO_ENABLED=0 go test ./...; fi

# --------------------------------------------------
# Build binary
# --------------------------------------------------
RUN cd controller && \
    CGO_ENABLED=0 \
    go build -o /flow-controller ./cmd/flow-controller

# --------------------------------------------------
# Runtime stage
# --------------------------------------------------
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

WORKDIR /

COPY --from=build /flow-controller /flow-controller

USER nonroot:nonroot

ENTRYPOINT ["/flow-controller"]
