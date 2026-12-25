# IncidentIQ API: multi-stage build.
#
# Stage 1 compiles a static binary (CGO_ENABLED=0: no C library, so it runs
# on an image that has none). Stage 2 is distroless: CA certificates (the
# Gemini calls need TLS), a non-root user, no shell or package manager.
# Migrations are embedded in the binary, so nothing else is copied.

FROM golang:1.27-alpine AS build
WORKDIR /src
# Dependencies first: this layer is rebuilt only when go.mod/go.sum change.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/incidentiq ./cmd/api

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/incidentiq /incidentiq
USER nonroot:nonroot
EXPOSE 8080 9091
ENTRYPOINT ["/incidentiq"]
