FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/freebeamer-vehicles ./cmd/freebeamer-vehicles

FROM alpine:3.22

WORKDIR /app
RUN apk add --no-cache ca-certificates && adduser -D -H -u 10001 vehicles \
    && mkdir -p /data/blobs && chown -R vehicles:vehicles /data
COPY --from=build /out/freebeamer-vehicles /app/freebeamer-vehicles

USER vehicles
EXPOSE 8080
VOLUME ["/data"]

ENTRYPOINT ["/app/freebeamer-vehicles"]
CMD ["serve", "--addr", ":8080"]
