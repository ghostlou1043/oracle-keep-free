# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/keepalive ./cmd/keepalive \
    && mkdir -p /out/data && chmod 0750 /out/data

FROM scratch
COPY --from=build /out/keepalive /keepalive
COPY --from=build --chown=65532:65532 /out/data /var/lib/keepalive
USER 65532:65532
# 本地全机 non_idle=100-idle% 实验起点；不是 OCI 指标。
ENV TARGET_CPU_PERCENT=10 \
    DAILY_QUALIFIED_DURATION=3h \
    QUALIFY_CPU_PERCENT=8 \
    CALIBRATION_MODE=false \
    TIME_ZONE=UTC \
    STATE_PATH=/var/lib/keepalive/state-nonidle.json \
    STATE_SAVE_INTERVAL=30s \
    CHECK_INTERVAL=5s \
    LOG_INTERVAL=30s \
    MAX_LOAD_PERCENT=15 \
    YIELD_CPU_PERCENT=0 \
    DUTY_CYCLE=100ms \
    MAX_WORKERS=0 \
    CPU_STAT_PATH=/host/proc/stat \
    HEARTBEAT_PATH=/run/keepalive/heartbeat
HEALTHCHECK --interval=30s --start-period=60s --timeout=5s --retries=3 \
    CMD ["/keepalive", "healthcheck"]
ENTRYPOINT ["/keepalive"]
