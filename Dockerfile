FROM golang:1.27-trixie AS builder
WORKDIR /src
COPY . .
RUN CGO_ENABLED=1 go build -o rescue-api .

FROM debian:trixie-slim
RUN set -eu \
    && apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder /src/rescue-api /app/rescue-api

ENTRYPOINT ["/app/rescue-api"]
