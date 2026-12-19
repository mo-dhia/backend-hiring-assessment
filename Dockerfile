FROM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS source
WORKDIR /src
ENV GOTOOLCHAIN=local CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .

FROM source AS build-ads
RUN go build -mod=readonly -trimpath -o /service ./ads/internal/cmd/ads-api

FROM source AS build-users
RUN go build -mod=readonly -trimpath -o /service ./users/internal/cmd/users-api

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS runtime
# Remove this step once the pinned image includes the fix for CVE-2026-124747.
RUN apk add --no-cache --upgrade \
    'busybox>=1.38.0-r12' 'busybox-binsh>=1.38.0-r12' 'ssl_client>=1.38.0-r12'
USER 65532:65532
ENTRYPOINT ["/service"]

FROM runtime AS ads
COPY --from=build-ads /service /service

FROM runtime AS users
COPY --from=build-users /service /service
