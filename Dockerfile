# syntax=docker/dockerfile:1

# ---------- build stage ----------
FROM golang:1.25-alpine AS build
WORKDIR /src

RUN apk add --no-cache ca-certificates

# Cache module downloads separately from source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Static binaries (CGO disabled) for a minimal runtime image.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/seed ./cmd/seed

# ---------- runtime stage ----------
FROM alpine:3.22

RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 stocky

WORKDIR /app
COPY --from=build /out/server /app/server
COPY --from=build /out/seed /app/seed

USER stocky
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/app/server"]
