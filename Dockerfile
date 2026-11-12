# Build the manager binary
FROM --platform=$BUILDPLATFORM golang:1.23.4 AS builder
ARG LDFLAGS=" -s -w"
ARG GOPROXY=https://proxy.golang.org,direct

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source
COPY main.go main.go
COPY apis/ apis/
COPY pkg/ pkg/
COPY cloudprovider/ cloudprovider/

# Build
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -a -ldflags "${LDFLAGS}" -o manager main.go

# Use Alpine as a minimal base image to package the manager binary
FROM alpine:3.20
WORKDIR /
COPY --from=builder /workspace/manager .

ENTRYPOINT ["/manager"]
