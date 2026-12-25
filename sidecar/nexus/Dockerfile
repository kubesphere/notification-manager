# Use of this source code is governed by an Apache license
# that can be found in the LICENSE file.

ARG GO_IMAGE=golang:1.26
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS tenant-sidecar
WORKDIR /src
COPY . .
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -mod=vendor -trimpath -ldflags="-s -w" -o /nexus-sidecar .

FROM kubesphere/distroless-static:nonroot
WORKDIR /
COPY --from=tenant-sidecar /nexus-sidecar .
USER 65532:65532
ENTRYPOINT ["/nexus-sidecar"]
