FROM golang:1.26-alpine AS builder

WORKDIR /app
RUN apk add --no-cache git ca-certificates

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o /tyrelink-api ./cmd/api

FROM alpine:3.23
WORKDIR /app
RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /tyrelink-api /app/tyrelink-api
COPY migrations /app/migrations

ENV TYRELINK_ENV=production LISTEN_HOST=0.0.0.0
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/app/tyrelink-api"]

