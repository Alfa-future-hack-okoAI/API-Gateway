FROM golang:1.27-alpine AS build

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/api-gateway ./cmd/api-gateway

FROM alpine:3.22
RUN apk add --no-cache ca-certificates \
    && addgroup -S gateway \
    && adduser -S -G gateway -h /nonexistent -s /sbin/nologin gateway
COPY --from=build /out/api-gateway /usr/local/bin/api-gateway

USER gateway:gateway
EXPOSE 8088
ENTRYPOINT ["/usr/local/bin/api-gateway"]
