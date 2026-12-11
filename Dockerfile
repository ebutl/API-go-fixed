# syntax=docker/dockerfile:1

FROM golang:1.24-bookworm AS builder
WORKDIR /src

# copy everything first — go.sum is absent, so we regenerate it in-build
COPY . .

# generate go.sum from go.mod using tls-client's pinned dependency graph
RUN go mod tidy

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -tags netgo -trimpath -ldflags="-s -w" -o /out/server .

FROM alpine:3.20 AS runner
RUN adduser -D -u 1001 appuser \
 && apk add --no-cache ca-certificates tzdata

WORKDIR /app
COPY --from=builder /out/server /app/server

USER appuser
ARG PORT=10000
ENV PORT=$PORT
EXPOSE $PORT

ENTRYPOINT ["/app/server"]
