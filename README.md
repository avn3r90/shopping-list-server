# Shopping List Server (Offline-First)

Samohostowany serwer API `v1` dla wspólnych list zakupów (offline-first) zgodny z kontraktem [`./API.md`](./API.md).

## Szybki start (własny serwer w 5 minut)

Wymagania: Linux (x86_64 lub ARM, np. Raspberry Pi / VPS) z zainstalowanym **Docker** i **Docker Compose** oraz otwarte porty `80`/`443` (lub własne reverse proxy / Tailscale).

1. **Sklonuj repozytorium i przejdź do katalogu projektu:**
   ```bash
   git clone http://git.ez/fi9o/shopping-list-server.git
   cd shopping-list-server
   ```
2. **Skonfiguruj plik `.env`:**
   ```bash
   cp .env.example .env
   ```
   Edytuj `.env` i ustaw `DOMAIN`:
   - **Publiczna domena z własnym certyfikatem Let's Encrypt (bez innego proxy przed Caddy):**
     ```env
     DOMAIN=https://zakupy.twojadomena.pl
     ```
   - **Za zewnętrznym reverse proxy, które samo terminuje HTTPS (np. Nginx / inne Caddy / Cloudflare / Tailscale):**
     ```env
     DOMAIN=http://zakupy.twojadomena.pl
     ```
     *(Zapobiega to pętli przekierowań `308` między zewnętrznym proxy a wewnętrznym Caddy).*
   - **Lokalnie w sieci LAN / do testów:** zostaw `DOMAIN=localhost`.
3. **Uruchom serwer i Caddy:**
   ```bash
   docker compose up -d --build
   ```
4. **Sprawdź działanie API:**
   ```bash
   curl -i https://zakupy.twojadomena.pl/api/v1/health
   # oczekiwane: HTTP 200 {"api_version":"v1",...,"status":"ok"}
   ```
5. **Wygeneruj pierwszy token zaproszenia (administrator):**
   ```bash
   docker compose exec server /usr/local/bin/server invite create
   ```
6. **Połącz aplikację Android:** wpisz adres serwera (`https://zakupy.twojadomena.pl`) oraz wygenerowany `Invite Token` (lub otwórz `Invite URI`). Kolejnych domowników dodasz przez `invite create --type new_user --role member`.

## Poradnik administratora (tokeny, użytkownicy, urządzenia)

Wszystkie przykłady poniżej zakładają uruchomienie w Dockerze (`docker compose exec server /usr/local/bin/server ...`). Jeśli uruchamiasz binarkę bezpośrednio na hoście, zastąp ten początek przez np. `./shoplist-server-linux-arm64 --db ./data/shoplist.db ...`.

### 1. Tworzenie tokenów i dodawanie domowników

- **Pierwszy administrator (gdy baza jest pusta):**
  ```bash
  docker compose exec server /usr/local/bin/server invite create
  ```
- **Nowy domownik (rola `member`, token ważny np. 48 godzin):**
  ```bash
  docker compose exec server /usr/local/bin/server invite create --type new_user --role member --ttl 48h
  ```
- **Kolejne urządzenie istniejącego użytkownika (np. tablet lub nowy telefon):**
  1. Sprawdź `USER_UUID` użytkownika:
     ```bash
     docker compose exec server /usr/local/bin/server user list
     ```
  2. Wygeneruj token typu `link_device`:
     ```bash
     docker compose exec server /usr/local/bin/server invite create --type link_device --user-id <USER_UUID>
     ```
- **Podgląd i unieważnianie nieużytych zaproszeń:**
  ```bash
  docker compose exec server /usr/local/bin/server invite list
  docker compose exec server /usr/local/bin/server invite revoke <INVITE_UUID>
  ```

### 2. Zarządzanie użytkownikami (`user`)

```bash
# Lista wszystkich użytkowników (UUID, nazwa, rola, status disabled)
docker compose exec server /usr/local/bin/server user list

# Tymczasowe zablokowanie konta (unieważnia dostęp, ale zachowuje konto)
docker compose exec server /usr/local/bin/server user disable <USER_UUID>

# Trwałe usunięcie użytkownika wraz z jego urządzeniami i listami prywatnymi
docker compose exec server /usr/local/bin/server user delete <USER_UUID>
```

### 3. Zarządzanie urządzeniami (`device`)

```bash
# Lista urządzeń (UUID urządzenia, UUID użytkownika, nazwa, last_seen_at)
docker compose exec server /usr/local/bin/server device list

# Unieważnienie tokenu urządzenia (np. zgubiony telefon — klient dostanie 401 TOKEN_REVOKED)
docker compose exec server /usr/local/bin/server device revoke <DEVICE_UUID>

# Trwałe usunięcie urządzenia z bazy
docker compose exec server /usr/local/bin/server device delete <DEVICE_UUID>
```

### 4. Konserwacja bazy, list i wersja serwera

```bash
# Sprawdzenie wersji serwera
docker compose exec server /usr/local/bin/server version

# Ręczne wygaszenie starych pustych/wykreślonych list (domyślnie automatycznie co 5m po 1h)
docker compose exec server /usr/local/bin/server prune-lists

# Ręczne usunięcie nieaktywnych kont/urządzeń (domyślnie co 6h po 60 dniach bezczynności)
docker compose exec server /usr/local/bin/server prune

# Ręczna konserwacja SQLite (stare tombstone'y, idempotency_records, zaproszenia + WAL checkpoint + VACUUM)
docker compose exec server /usr/local/bin/server prune-db

# Ręczne udostępnienie listy innemu użytkownikowi (przydatne przy HOUSEHOLD_SHARED=false)
docker compose exec server /usr/local/bin/server list add-member <LIST_UUID> <USER_UUID>
```

## Stack

- **Go** (stdlib `net/http` z routerem wzorców, bez zewnętrznych frameworków webowych)
- **SQLite** przez `modernc.org/sqlite` (czyste Go, bez CGO) z migracjami wbudowanymi przez `embed`
- **WebSocket**: `github.com/coder/websocket` (ping/pong 30s/15s, broadcast sygnałów `sync_available` z pominięciem autora)
- **FCM**: `firebase.google.com/go/v4` (wiadomości `data`-only z oknem grupowania i automatycznym usuwaniem wygasłych tokenów)
- **Parser przepisów**: `github.com/PuerkitoBio/goquery` (JSON-LD `schema.org/Recipe` + dedykowane parsery HTML dla `jadlonomia.com`, `aniagotuje.pl`, `kwestiasmaku.com` i `rozkoszny.pl`, ochrona SSRF)
- **Docker**: wieloetapowy build statycznej binarki na bazie `alpine:latest` + reverse proxy `caddy:alpine`

## Struktura projektu

```text
.
├── cmd/server/            # Punkt wejścia serwera HTTP/WS oraz CLI (invite, device, user, prune-db)
├── internal/
│   ├── api/               # Router net/http, middleware auth/rate-limit, handlery REST
│   ├── store/             # SQLite + embedowane migracje, modele, LWW, idempotency_records
│   ├── sync/              # Warstwa koordynacji delta sync i powiadamiania obserwatorów
│   ├── notify/            # Hub WebSocket (/ws) oraz FCMNotifier z oknem grupowania
│   └── recipes/           # Fetcher (SSRF protection) + parser JSON-LD/HTML
├── Dockerfile
├── docker-compose.yml
├── Caddyfile
└── .env.example
```

## Gotowe binarki (Raspberry Pi Zero 2 / Linux)

W katalogu głównym znajdują się gotowe statyczne binarki Linuksa (`CGO_ENABLED=0`), dzięki czemu na Raspberry Pi Zero 2 nie trzeba instalować Go ani kompilować ze źródeł:

- `shoplist-server-linux-arm64` — Raspberry Pi Zero 2 W (Raspberry Pi OS **64-bit** / `aarch64`)
- `shoplist-server-linux-armv7` — Raspberry Pi Zero 2 W (Raspberry Pi OS **32-bit** / `armv7l`)
- `shoplist-server-linux-amd64` — serwery x86_64

Domyślny `Dockerfile` automatycznie wybiera właściwą binarkę dla architektury hosta na `alpine:latest` (budowa trwa kilka sekund). Jeśli wolisz zbudować obraz ze źródeł, użyj `Dockerfile.source`.

### Uruchomienie bezpośrednio na Raspberry Pi Zero 2 (bez Dockera)

```bash
# Dla RPi OS 64-bit:
chmod +x ./shoplist-server-linux-arm64
./shoplist-server-linux-arm64 invite create
./shoplist-server-linux-arm64 serve --addr :8080 --db ./data/shoplist.db
```

*(Dla RPi OS 32-bit użyj analogicznie `./shoplist-server-linux-armv7`).*

## Uruchomienie w Dockerze (zalecane)

1. Skopiuj plik konfiguracji środowiskowej:
   ```bash
   cp .env.example .env
   ```
   Ustaw `DOMAIN` (np. `zakupy.twojadomena.pl` — Caddy automatycznie uzyska certyfikat TLS z Let's Encrypt; lokalnie zostaw `localhost`).

2. Zbuduj i uruchom kontenery:
   ```bash
   docker compose up -d --build
   ```

3. Sprawdź zdrowie serwera:
   ```bash
   curl https://zakupy.twojadomena.pl/api/v1/health
   # lub lokalnie:
   curl -k https://localhost/api/v1/health
   ```

4. Wygeneruj pierwsze zaproszenie administratora przez subkomendę CLI:
   ```bash
   docker compose exec server /usr/local/bin/server invite create
   ```
   Gdy w bazie nie ma jeszcze żadnego użytkownika, domyślnie tworzone jest zaproszenie dla roli `admin`. Wydrukowany `invite_token` (lub `invite_uri`) użyj w aplikacji Android (`POST /api/v1/auth/redeem`).

## Kopia zapasowa i odtwarzanie SQLite

Baza działa w trybie WAL z uprawnieniami `0600`. Bezpieczny backup wykonuje skrypt [scripts/backup.sh](./scripts/backup.sh):

```bash
DB_PATH=./data/shoplist.db BACKUP_DIR=./backups ./scripts/backup.sh
```

Dla kontenera Docker (zatrzymaj zapisy na czas odtwarzania):

```bash
# Kopia z wolumenu Dockera:
docker compose exec -T server sh -c 'cat /data/shoplist.db' > shoplist-snapshot.db # lub użyj sqlite3 .backup na hoście

# Odtwarzanie z kopii zapasowej:
docker compose stop server
docker compose run --rm --no-deps -v "$(pwd)/backups:/backups:ro" --entrypoint sh server \
  -c 'cp /backups/shoplist-YYYYMMDDTHHMMSSZ.db /data/shoplist.db && rm -f /data/shoplist.db-wal /data/shoplist.db-shm && chmod 600 /data/shoplist.db'
docker compose start server
```

## Bezpieczeństwo i weryfikacja CI

Model zagrożeń oraz lista kontrolna po wdrożeniu znajdują się w [SECURITY.md](./SECURITY.md).

```bash
# Pełna weryfikacja (go vet + testy + skan podatności govulncheck):
./scripts/verify.sh

# Lub ręcznie:
go vet ./...
go test -v -count=1 ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

## Konfiguracja Firebase (FCM)

Serwer wysyła ciche powiadomienia `data`-only (`type: "sync_available"`) do urządzeń, które nie mają aktualnie otwartego połączenia WebSocket i nie były jedynym autorem zmian w oknie grupowania.

1. W [Firebase Console](https://console.firebase.google.com/) utwórz projekt i dodaj aplikację Android (pobierz `google-services.json` do aplikacji klienckiej).
2. Przejdź do **Project settings -> Service accounts -> Generate new private key** i pobierz plik JSON klucza konta usługi.
3. Umieść plik jako `firebase-service-account.json` w katalogu głównym projektu i w `docker-compose.yml` odkomentuj montowanie wolumenu:
   ```yaml
   volumes:
     - shoplist_data:/data
     - ./firebase-service-account.json:/secrets/firebase.json:ro
   ```
4. W pliku `.env` ustaw:
   ```env
   FIREBASE_CREDENTIALS_FILE=/secrets/firebase.json
   FCM_DEBOUNCE_WINDOW=7s
   ```
   *(Alternatywnie możesz przekazać zawartość klucza w `FIREBASE_CREDENTIALS_JSON` bez montowania pliku).*
5. Zrestartuj kontener:
   ```bash
   docker compose up -d server
   ```
   Jeśli żadne poświadczenia Firebase nie są ustawione, serwer uruchomi się poprawnie z wyłączonym FCM (`fcm_disabled` w logach) i nadal będzie obsługiwać REST oraz WebSocket `/ws`.

## Uruchomienie lokalne i testy (bez Dockera)

```bash
# Uruchomienie wszystkich testów (SQLite :memory:, sync, auth, WS, FCM, parser przepisów)
go test -v ./...

# Utworzenie pierwszego zaproszenia
go run ./cmd/server invite create

# Start serwera
go run ./cmd/server serve --addr :8080 --db ./data/shoplist.db
```

## Zmienne środowiskowe

| Zmienna | Domyślna wartość | Opis |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | Adres nasłuchiwania HTTP/WS |
| `DB_PATH` | `./data/shoplist.db` | Ścieżka do pliku bazy SQLite (prawa `0600`) |
| `HOUSEHOLD_SHARED` | `true` | Automatyczne współdzielenie wszystkich list pomiędzy aktywnymi użytkownikami instancji (`false` = izolacja per lista) |
| `TRUSTED_PROXIES` | *(puste)* | Lista CIDR/IP zaufanych proxy dla `X-Forwarded-For` |
| `RECIPE_ALLOWED_DOMAINS` | `jadlonomia.com,...` | Dozwolone domeny importu przepisów (tylko HTTPS) |
| `WS_ALLOWED_ORIGINS` | *(puste)* | Dozwolone nagłówki `Origin` dla `/api/v1/ws` |
| `INACTIVITY_TTL` | `1440h` (60 dni) | Czas bezczynności, po którym nieaktywne urządzenia i użytkownicy są automatycznie usuwani |
| `INACTIVITY_PRUNE_INTERVAL` | `6h` | Częstotliwość automatycznego czyszczenia nieaktywnych kont i urządzeń |
| `EXPIRED_LIST_TTL` | `1h` | Czas bez aktywnych niewykreślonych produktów i bez zmian, po którym listy (poza stałą `"Zakupy"` i listami przypiętymi `is_pinned=true`) wygasają |
| `EXPIRED_LIST_INTERVAL` | `5m` | Częstotliwość sprawdzania wygasłych list |
| `DB_TOMBSTONE_RETENTION` | `720h` (30 dni) | Czas przechowywania usuniętych rekordów (`deleted=1`) i starych zaproszeń przed fizycznym usunięciem z SQLite (przesuwa `min_available_version`) |
| `DB_IDEMPOTENCY_RETENTION` | `168h` (7 dni) | Czas przechowywania rekordów w `idempotency_records` |
| `DB_MAINTENANCE_INTERVAL` | `6h` | Częstotliwość automatycznej konserwacji SQLite (`PruneDatabase` + `wal_checkpoint` + `VACUUM`) |
| `FCM_DEBOUNCE_WINDOW` | `7s` | Okno grupowania zmian przed wysłaniem pusha FCM |
| `FIREBASE_CREDENTIALS_FILE` | *(puste)* | Ścieżka do JSON klucza konta usługi Firebase (`:ro`) |
| `FIREBASE_CREDENTIALS_JSON` | *(puste)* | Zawartość JSON klucza konta usługi Firebase |
| `GOOGLE_APPLICATION_CREDENTIALS` | *(puste)* | Standardowa zmienna GCP ADC (fallback) |
