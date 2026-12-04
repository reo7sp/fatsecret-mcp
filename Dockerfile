FROM golang:1.26.11 AS builder

WORKDIR /usr/src/app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go build -o /usr/local/bin/app ./cmd/fatsecret-mcp


FROM debian:trixie-slim

WORKDIR /usr/src/app

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder /usr/local/bin/app /usr/local/bin/app

USER 8000:8000
ENV HTTP_ADDR=0.0.0.0:8000
EXPOSE 8000
CMD ["/usr/local/bin/app"]
