# The rock-solid image: the static binary alone, cross-compiled on the build platform for each
# platform buildx asks for, so a multi-arch build runs no emulation. GO_VERSION is go.mod's toolchain:
#   docker buildx build --build-arg GO_VERSION=$(sed -n 's/^toolchain go//p' go.mod) --platform linux/amd64,linux/arm64 .
ARG GO_VERSION
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETARCH
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -o /rock-solid ./cmd/rock-solid

FROM scratch
COPY --from=build /rock-solid /rock-solid
ENTRYPOINT ["/rock-solid"]
