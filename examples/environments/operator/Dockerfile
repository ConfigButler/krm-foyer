# The environments example's operator. Built from the repository root, whose Go module it is in:
#   docker build -f examples/environments/operator/Dockerfile .
FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY examples/environments/operator/ examples/environments/operator/
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/operator ./examples/environments/operator

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/operator /operator
USER 65532:65532
ENTRYPOINT ["/operator"]
