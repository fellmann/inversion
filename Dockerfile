FROM golang:1.26 AS build
WORKDIR /src
COPY server/ ./
# cgo für das native libbz2 (die Laufzeitbibliothek ist im Image enthalten); netgo/osusergo: DNS und Benutzer ohne libc-Plugins.
# Danach das Binary samt der per ldd ermittelten Bibliotheken für das leere Laufzeit-Image zusammenstellen.
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -tags netgo,osusergo -o /inversion . \
    && mkdir -p /rootfs /data \
    && for f in $(ldd /inversion | grep -o '/[^ )]*'); do cp -L --parents "$f" /rootfs; done

# Laufzeit: nur Binary, benötigte C-Bibliotheken, CA-Zertifikate und statische Dateien
FROM scratch
COPY --from=build /rootfs/ /
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /inversion /inversion
COPY --from=build --chown=10001:10001 /data /data
COPY public /public
ENV CACHE_DIR=/data PUBLIC_DIR=/public
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/inversion"]
