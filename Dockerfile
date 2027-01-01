# The krm-foyer image. `task image` builds it; CI and the release workflow run
# the same task, so there is one definition of what ships.

# Pinned by digest; Dependabot's docker ecosystem moves version and digest together.
FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/

ARG VERSION=dev
# The build cache is shared with the environments example's operator, which compiles the same
# Kubernetes libraries. CGO off: the runtime image has no libc. -trimpath keeps build paths out of the binary.
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/krm-foyer ./cmd/krm-foyer

# distroless static, nonroot: no shell, no package manager, UID 65532.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/krm-foyer /krm-foyer
USER 65532:65532
# 8080 is the origin, 9090 the metrics, which stay off it.
EXPOSE 8080 9090
ENTRYPOINT ["/krm-foyer"]
