FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/buckethost .
RUN mkdir -p /out/data/_tmp

FROM scratch
COPY --from=build /out/buckethost /buckethost
COPY --from=build --chown=65532:65532 /out/data /data
ENV DATA_DIR=/data PORT=8000
USER 65532:65532
VOLUME /data
EXPOSE 8000
HEALTHCHECK --interval=30s --timeout=3s --start-period=3s CMD ["/buckethost","-healthcheck"]
ENTRYPOINT ["/buckethost"]
