FROM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS source
WORKDIR /src
ENV GOTOOLCHAIN=local CGO_ENABLED=0
COPY go.mod go.sum ./
RUN test "$(go env GOVERSION)" = go1.26.12 && go mod download && go mod verify
COPY . .

FROM source AS build-ads
RUN go build -mod=readonly -trimpath -o /service ./ads/internal/cmd/ads-api

FROM source AS build-users
RUN go build -mod=readonly -trimpath -o /service ./users/internal/cmd/users-api

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS runtime
RUN apk upgrade --no-cache || (sleep 3 && apk upgrade --no-cache)
USER 65532:65532
ENTRYPOINT ["/service"]

FROM runtime AS ads
COPY --from=build-ads /service /service

FROM runtime AS users
COPY --from=build-users /service /service
