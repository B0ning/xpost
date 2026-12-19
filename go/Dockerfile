# Build from the repository root: docker build -f go/Dockerfile .
# This variant is kept in sync with the root Dockerfile so either file can
# produce a runnable image with fonts and public assets.
FROM golang:1.27 AS build
WORKDIR /app
COPY go ./go
COPY assets ./assets
COPY public ./public
WORKDIR /app/go
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/xpostd ./cmd/xpostd

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/xpostd /xpostd
COPY --from=build /app/assets /app/assets
COPY --from=build /app/public /app/public
ENV PORT=3000
ENV PUBLIC_DIR=/app/public
ENV FONT_FILE=/app/assets/fonts/PingFangSC-Medium.ttf
ENV FONT_FILE_SEMIBOLD=/app/assets/fonts/PingFangSC-Semibold.ttf
EXPOSE 3000
ENTRYPOINT ["/xpostd"]