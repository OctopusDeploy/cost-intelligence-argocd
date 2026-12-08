# Build stage: compiles the GitHub Action binary from the repository root so pkg/models is shared.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

WORKDIR /build

ARG TARGETOS
ARG TARGETARCH

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/pr-cost ./cmd/pr-cost
COPY pkg/models ./pkg/models
COPY pkg/prcost ./pkg/prcost

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o pr-cost ./cmd/pr-cost

# Runtime stage
FROM alpine:3.22

RUN apk add --no-cache ca-certificates

COPY --from=builder /build/pr-cost /usr/local/bin/pr-cost

ENTRYPOINT ["/usr/local/bin/pr-cost"]
