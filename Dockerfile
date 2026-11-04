FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/cache-server ./cmd/cache-server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/cache-server /cache-server
USER 65532:65532
EXPOSE 8080 9090
ENTRYPOINT ["/cache-server", "-admin-addr=:9090"]
