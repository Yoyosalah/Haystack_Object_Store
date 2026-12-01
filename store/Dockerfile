FROM golang:1.23-alpine AS builder
WORKDIR /src

COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /store ./cmd/store

FROM alpine:3.20
RUN apk add --no-cache wget
COPY --from=builder /store /store
RUN mkdir -p /data

ENV PORT=8080
ENV DATA_DIR=/data
EXPOSE 8080

ENTRYPOINT ["/store"]