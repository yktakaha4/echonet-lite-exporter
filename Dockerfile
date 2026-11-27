FROM golang:1.27.4 AS build
WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /echonet-lite-exporter .

FROM scratch
COPY --from=build /echonet-lite-exporter /echonet-lite-exporter
USER 65532:65532
EXPOSE 9806
ENTRYPOINT ["/echonet-lite-exporter", "--listen", "0.0.0.0"]
