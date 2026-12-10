# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/lumora ./cmd/lumora

FROM alpine:3.23
# ca-certificates untuk HTTPS ke Midtrans; folder media dimiliki user non-root.
RUN apk add --no-cache ca-certificates \
    && adduser -D -H -u 10001 lumora \
    && install -d -o lumora -g lumora /data/media
COPY --from=build /out/lumora /usr/local/bin/lumora
USER lumora
ENV HTTP_ADDR=0.0.0.0:8080 MEDIA_DIR=/data/media
EXPOSE 8080
ENTRYPOINT ["lumora"]
CMD ["serve"]
