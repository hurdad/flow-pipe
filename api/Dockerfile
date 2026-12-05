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
# Copy API module files
# --------------------------------------------------
COPY api/go.mod api/go.sum ./api/

# --------------------------------------------------
# Download deps (replace ../ now works)
# --------------------------------------------------
RUN cd api && go mod download

# --------------------------------------------------
# Copy source
# --------------------------------------------------
COPY gen ./gen
COPY pkg ./pkg
COPY api ./api

# --------------------------------------------------
# Build binary
# --------------------------------------------------
RUN cd api && \
    CGO_ENABLED=0 \
    go build -o /flow-api ./cmd/flow-api

# --------------------------------------------------
# Runtime stage
# --------------------------------------------------
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

WORKDIR /

COPY --from=build /flow-api /flow-api

EXPOSE 8080 9090

USER nonroot:nonroot

ENTRYPOINT ["/flow-api"]
