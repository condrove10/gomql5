# syntax=docker/dockerfile:1.7
ARG GO_IMAGE=golang:1.27-bookworm
FROM ${GO_IMAGE} AS build
WORKDIR /src
# go.sum is needed since the module has dependencies (nats.go for -transport nats);
# downloading before copying the sources keeps the module cache layer.
COPY go.mod go.sum ./
RUN go mod download
COPY protocol/ protocol/
COPY mt5/ mt5/
COPY examples/ examples/
RUN CGO_ENABLED=0 go build -trimpath -o /out/basic ./examples/basic

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/basic /basic
EXPOSE 7788
ENTRYPOINT ["/basic"]
