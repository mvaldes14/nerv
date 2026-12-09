# syntax=docker/dockerfile:1

ARG NERV_SOURCE_REVISION=unknown

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/nerv ./cmd/nerv

FROM gcr.io/distroless/static-debian12:nonroot
ARG NERV_SOURCE_REVISION=unknown
LABEL org.opencontainers.image.source=https://github.com/mvaldes14/nerv \
      org.opencontainers.image.revision=$NERV_SOURCE_REVISION
COPY --from=build /out/nerv /nerv
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/nerv"]
CMD ["serve", "--addr", ":8080"]
