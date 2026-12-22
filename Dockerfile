# One Dockerfile, one binary per image: docker build --build-arg SERVICE=wallet .
#
# The final image is distroless and non-root: no shell, no package manager, no
# CA bundle beyond the one distroless ships. The binary is static, so nothing
# else is needed at runtime.

# The exact patch go.mod declares: a floating tag builds with whatever an old
# cache holds.
FROM golang:1.26.12 AS build
ARG SERVICE
ARG VERSION=dev

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    test -n "${SERVICE}" || (echo "SERVICE build arg is required" >&2; exit 1) && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/app ./cmd/${SERVICE} && \
    mkdir -p /data/mail /data/statements

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app

# A fresh named volume mounted here inherits this ownership, which is how the
# non-root process can write statements and, with the file provider, mail.
COPY --from=build --chown=nonroot:nonroot /data /data

# The service reads configuration from the environment and writes nothing
# except statements and, for the file provider, mail. Both are volumes.
USER nonroot:nonroot
ENTRYPOINT ["/app"]
