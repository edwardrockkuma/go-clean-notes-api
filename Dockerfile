# Two stages: build a static binary, then copy only that binary into distroless.
# Image tags are written out in full (not passed as ARG) and were each published
# at least 14 days before they were chosen; see docs/decisions.md D13.

FROM golang:1.27.4-alpine3.24 AS build

ENV CGO_ENABLED=0
WORKDIR /src

# go.mod and go.sum first, so this layer is cached until the dependencies change.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go build -trimpath -o /out/api ./cmd/api

# distroless has no version tags, only the rebuilt-in-place "nonroot", so the
# digest is what pins it. The image runs as uid 65532 by default.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931

COPY --from=build /out/api /api
EXPOSE 8080
ENTRYPOINT ["/api"]
