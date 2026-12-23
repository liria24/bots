# syntax=docker/dockerfile:1

FROM golang:1.27.5-trixie AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bots ./cmd/bots

FROM alpine:3.21 AS runtime

RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /out/bots /usr/local/bin/bots

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/bots"]
