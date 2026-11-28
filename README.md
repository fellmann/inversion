# Wolken 3D (ICON-D2)

3D-Visualisierung der ICON-D2-Wolkenschichten (DWD) um einen frei wählbaren Ort (Standard: Freiburg),
20 × 20 km, mit Gelände und Zeitstrahl.
Backend Go (keine Go-Abhängigkeiten, bzip2 über die C-Bibliothek libbz2), Frontend statisch (three.js via CDN).

## Start
    docker compose up -d --build      # http://localhost:8080
    # oder ohne Docker (Go ≥ 1.26; mit gcc und libbz2, sonst CGO_ENABLED=0 mit langsamerem bzip2), im Projektordner:
    PUBLIC_DIR=../public go -C server run .

Beim ersten Aufruf lädt der Server den aktuellen ICON-D2-Lauf im Hintergrund, das Frontend zeigt den Fortschritt.
Danach prüft ein Aufruf höchstens alle 10 Minuten, ob ein neuer Lauf vorliegt oder weitere Stunden nötig sind; bis
dahin werden die vorhandenen Daten angezeigt (mit Statusanzeige in der UI). Ohne Aufrufe wird nichts geladen.
Alte Daten werden nach erfolgreichem Update gelöscht.

**Zeitraum:** bis zum nächsten Tag 15 Uhr (Europe/Berlin), mindestens 24 h ab jetzt (plus 3 h Reserve bis zum
nächsten Lauf), maximal die 48 h des Modells. Die Zeitleiste beginnt beim Start des Modelllaufs. Wächst der Bedarf
(z. B. nach Mitternacht), werden nur die fehlenden Stunden nachgeladen.

### Hinter Caddy (unter `/inversion`)
Caddy und der Dienst im selben Docker-Netz:

    redir /inversion /inversion/ 308
    handle_path /inversion/* {
        encode zstd gzip
        reverse_proxy inversion:8080
    }

Dann ist die Portfreigabe `ports:` in `docker-compose.yml` nicht nötig.

### Umgebungsvariablen
`ADDR` (`:8080`), `CACHE_DIR` (`cache`, im Container `/data`), `PUBLIC_DIR` (`public`), `TIMEZONE` (`Europe/Berlin`),
`PARALLEL` (gleichzeitige Downloads, 8), `DWD_BASE`, `DEM_URL`.

### Tests
    go -C server test ./...           # ohne Netz; der Pipeline-Test braucht `bzip2` im PATH

## Ortsauswahl
Oben links: Suchfeld (Open-Meteo-Geocoding) und Button „Aktueller Standort". Der Ort steht in der URL
(`?lat=&lon=&name=`) und wird im Browser gemerkt. Orte außerhalb des ICON-D2-Gebiets (Deutschland und Umgebung)
werden mit einer Meldung abgelehnt. Marker (Orte, Gipfel, Täler) erscheinen nur, wenn sie im Kartenbereich liegen.

## Datenhaltung
Der letzte Lauf wird für das **gesamte** Modellgebiet kompakt zwischengespeichert: je Schicht und Stunde 1 Byte pro
Gitterpunkt, je Stunde drei 2D-Felder (`t_2m`, `tot_prec`, `snow_gsp`, gepackte Rohdaten), alles deflate; dazu
einmalig die Schichthöhen `hhl`. Der Platzbedarf wächst mit der Zahl der Stunden. Das Zwischenformat für einen Ort wird
erst bei der Anfrage daraus berechnet (~1 s) und pro Ort/Lauf gecacht (`loc/`, max. 40 Orte).

## Aufbau
- `server/main.go` – Konfiguration, HTTP-API, statische Dateien, Ortscache
- `server/update.go` – Prüfung auf neuen Lauf, Zeitraum, Download (`clc`, `hhl`, 2D-Felder), Aufräumen
- `server/grib.go` – eigener GRIB2-Decoder (Simple Packing, Bitmap, konstante Felder)
- `server/store.go` – Dateiformat des Laufcaches
- `server/location.go` – schneidet das Gebiet um den Ort aus und interpoliert auf ein 1-km-Raster
- `server/terrain.go` – Gelände 100 m aus Terrarium-DEM-Kacheln
- API: `api/clouds?lat=&lon=`, `api/terrain?lat=&lon=`, `api/status`
- `public/place.js` – Ortssuche; `public/app.js` – 3D-Szene

## Zwischenformat (`cloud3d/1`)
`nx, ny, nz`, `times[]`, `heights` ((nz+1)·ny·nx Halbflächenhöhen in m ü. NN, unten→oben),
`clc[t]` (nz·ny·nx Wolkenbedeckung 0–100 %, Index `(l·ny + j)·nx + i`, i = West→Ost, j = Süd→Nord), `center`.
Optional `surface` (je Zeitschritt ny·nx Werte): `t2m` (°C, 2 m über Modellgelände), `precip` (mm in der Stunde vor dem
Zeitschritt, Schritt 0 = 0), `snow` (Schneeanteil am Niederschlag in %). Im Frontend optional als Temperaturzahlen auf
dem Gelände und als animierter Regen/Schnee.

## Test-Parameter (URL)
- `?simulate=update` – spielt die Anzeige „neuer Modelllauf wird geladen → verfügbar" nach (ca. 15 s), ohne Server-Update
- `?t=<n>` – Startzeitschritt, `?sub=<1..6>` – horizontale Feinunterteilung der Wolken
