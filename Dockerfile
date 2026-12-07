# === BUILD STAGE ===
FROM golang:1.25-alpine AS builder

LABEL org.opencontainers.image.source="https://github.com/Bastien-Antigravity/watchdog-agent"

# Install build dependencies
RUN apk add --no-cache git gcc musl-dev ca-certificates tzdata

WORKDIR /workspace

# Clone shared library modules for go.work resolution in builder stage
ARG FLEET_SYNC_SHA=develop
RUN git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/microservice-toolbox.git /workspace/microservice-toolbox && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/distributed-config.git /workspace/distributed-config && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/safe-socket.git /workspace/safe-socket && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/universal-logger.git /workspace/universal-logger && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/flexible-logger.git /workspace/flexible-logger

WORKDIR /workspace/watchdog-agent
COPY . .

# Initialize workspace go.work for cloned sibling modules and build binary (fail fast if VERSION.txt missing)
RUN cd /workspace && \
    go work init ./watchdog-agent ./microservice-toolbox ./distributed-config ./safe-socket ./universal-logger ./flexible-logger && \
    cd /workspace/watchdog-agent && \
    VERSION=$(cat VERSION.txt) && \
    CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w -X 'github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/version.BuildVersion=${VERSION}'" -o /watchdog-agent-bin ./cmd/watchdog-agent

# === RUNTIME STAGE ===
FROM alpine:3.20

LABEL org.opencontainers.image.source="https://github.com/Bastien-Antigravity/watchdog-agent"

# Install runtime dependencies
RUN apk add --no-cache ca-certificates tzdata && mkdir -p /watchdog-agent/state

WORKDIR /watchdog-agent

# Copy binary and VERSION.txt from builder stage
COPY --from=builder /watchdog-agent-bin /watchdog-agent/watchdog-agent
COPY --from=builder /workspace/watchdog-agent/VERSION.txt /watchdog-agent/VERSION.txt

# Set the entrypoint
ENTRYPOINT ["/watchdog-agent/watchdog-agent"]
