FROM golang:alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/clp ./cmd/clp

FROM scratch
COPY --from=build /out/clp /clp
USER 65532:65532
EXPOSE 8787/tcp 8788/udp
ENTRYPOINT ["/clp"]
CMD ["server", "-signal", ":8787", "-udp", ":8788"]
