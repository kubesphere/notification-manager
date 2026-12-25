# Use of this source code is governed by an Apache license
# that can be found in the LICENSE file.

IMG ?= kubesphere/notification-tenant-sidecar-nexus:v1.0.0
AMD64 ?= -amd64
PLATFORMS ?= linux/amd64,linux/arm64
GO_IMAGE ?= golang:1.26
IMAGE ?= $(IMG)

.PHONY: all tenant-sidecar docker-build docker-build-amd64 push-amd64 test build image
all: docker-build

# Build the tenant sidecar binary.
tenant-sidecar:
	go build -mod=readonly -o tenant-sidecar .

# Prepare private dependencies outside Docker without copying Git credentials.
# Each build owns its context so parallel builds never modify the source tree.
define build-image
	@set -eu; \
	context=$$(mktemp -d); \
	trap 'rm -rf "$$context"' EXIT; \
	go mod vendor -o "$$context/vendor"; \
	cp Dockerfile .dockerignore go.mod go.sum *.go "$$context/"; \
	$(1) --build-arg GO_IMAGE="$(GO_IMAGE)" -f "$$context/Dockerfile" -t "$(2)" "$$context"
endef

# Build and publish the multi-platform image.
docker-build:
	$(call build-image,docker buildx build --platform $(PLATFORMS) --push,$(IMG))

# Build the local amd64 image.
docker-build-amd64:
	$(call build-image,DOCKER_BUILDKIT=1 docker build --platform linux/amd64,$(IMG)$(AMD64))

push-amd64:
	docker push "$(IMG)$(AMD64)"

test:
	go test -race ./...

# Keep the local build and offline packaging entry points.
build:
	CGO_ENABLED=0 GOOS=linux go build -mod=readonly -ldflags="-s -w" -o nexus-sidecar .

image:
	$(call build-image,DOCKER_BUILDKIT=1 docker build,$(IMAGE))
