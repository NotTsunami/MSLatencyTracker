# --- Build stage ---
FROM golang:1.27-alpine3.25 AS builder

WORKDIR /app

# Cache the dependency layer separately from the source.
COPY go.mod go.sum ./
RUN go mod download

# CGO_ENABLED=0 produces a statically linked binary that runs on plain alpine
# (the SQLite driver is pure Go, so no C toolchain is needed).
COPY . .
RUN CGO_ENABLED=0 go build -o /mslatencytracker .

# --- Runtime stage ---
FROM alpine:3.25

# /data holds the SQLite file. Creating it owned by app means a fresh named
# volume mounted there inherits that ownership, so the non-root user can write.
RUN adduser -D -H -u 10001 app \
    && mkdir /data && chown app:app /data

WORKDIR /app
COPY --from=builder /mslatencytracker /app/mslatencytracker

ENV DATABASE_PATH=/data/mslatency.db

# The binary only needs to bind :8080 and open outbound sockets — no root.
USER app

EXPOSE 8080

CMD ["/app/mslatencytracker"]
