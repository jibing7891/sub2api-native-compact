FROM golang:1.26-alpine AS build
WORKDIR /src
COPY main.go v2_result.go handoff.go continuation.go transcript.go ./
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -o /out/native-compact-proxy main.go v2_result.go handoff.go continuation.go transcript.go

FROM python:3.14-slim
WORKDIR /app
COPY --from=build /out/native-compact-proxy /usr/local/bin/native-compact-proxy
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/native-compact-proxy"]
