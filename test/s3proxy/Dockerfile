# Keep the local store instrumentation a separate, dependency-free module.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -o /s3proxy .

FROM alpine:3.20
COPY --from=build /s3proxy /s3proxy
EXPOSE 9000 9100
ENTRYPOINT ["/s3proxy"]
