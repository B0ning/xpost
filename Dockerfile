FROM golang:1.27 AS build
WORKDIR /app
COPY go ./go
# Only the fonts the renderer uses: the full assets/ directory is 56MB of
# unused Noto fonts.
COPY assets/fonts/PingFangSC-Medium.ttf ./assets/fonts/
COPY assets/fonts/PingFangSC-Semibold.ttf ./assets/fonts/
COPY assets/fonts/NotoSansKR-Regular.ttf ./assets/fonts/
COPY assets/fonts/NotoSansSC-Medium.ttf ./assets/fonts/
COPY assets/fonts/NotoSansArabic-Regular.ttf ./assets/fonts/
COPY assets/fonts/NotoSansThai-Regular.ttf ./assets/fonts/
COPY assets/fonts/NotoSansDevanagari-Regular.ttf ./assets/fonts/
COPY assets/fonts/NotoSansKannada-Regular.ttf ./assets/fonts/
COPY assets/fonts/NotoEmoji-Regular.ttf ./assets/fonts/
COPY public ./public
WORKDIR /app/go
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/xpostd ./cmd/xpostd && \
    mkdir -p /out/data && chown 65532:65532 /out/data

FROM gcr.io/distroless/static-debian12:nonroot
# distroless nonroot runs as uid/gid 65532. Prepare the persistent-volume mount
# point with that ownership so a fresh named volume is writable by the store.
COPY --from=build --chown=65532:65532 /out/xpostd /xpostd
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build /app/assets /app/assets
COPY --from=build /app/public /app/public
ENV PORT=3000
ENV PUBLIC_DIR=/app/public
ENV FONT_FILE=/app/assets/fonts/PingFangSC-Medium.ttf
ENV FONT_FILE_SEMIBOLD=/app/assets/fonts/PingFangSC-Semibold.ttf
ENV FONT_FILE_EMOJI=/app/assets/fonts/NotoEmoji-Regular.ttf
ENV FONT_FILE_FALLBACKS=/app/assets/fonts/NotoSansSC-Medium.ttf,/app/assets/fonts/NotoSansKR-Regular.ttf,/app/assets/fonts/NotoSansArabic-Regular.ttf,/app/assets/fonts/NotoSansThai-Regular.ttf,/app/assets/fonts/NotoSansDevanagari-Regular.ttf,/app/assets/fonts/NotoSansKannada-Regular.ttf,/app/assets/fonts/NotoEmoji-Regular.ttf
EXPOSE 3000
ENTRYPOINT ["/xpostd"]
