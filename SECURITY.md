# Bezpieczeństwo serwera Shopping List (`SECURITY.md`)

## 1. Model zagrożeń (Threat Model)

Serwer jest wystawiony w publicznym internecie (za reverse proxy Caddy kończącym TLS) i przechowuje prywatne listy zakupów domowników oraz tokeny urządzeń. Każde żądanie z sieci traktowane jest jako potencjalnie wrogie.

| Aktor zagrożenia | Cel ataku | Wektor ataku | Jak zagrożenie jest adresowane |
|---|---|---|---|
| **Zewnętrzny napastnik (internet)** | Przejęcie dostępu bez zaproszenia (brute-force tokenów) | Masowe odpytywanie `/api/v1/auth/redeem` lub zgadywanie `device_token` / `ws-ticket` | Rejestracja całkowicie zamknięta (tylko CLI `invite create`). Token zaproszenia ≥128 bitów, token urządzenia ≥256 bitów z `crypto/rand`. W bazie wyłącznie hashe SHA-256 porównywane w stałym czasie (`subtle.ConstantTimeCompare`). Rate limiting per IP + czasowa blokada po serii nieudanych prób; jednolite odpowiedzi błędów bez enumeracji. |
| **Zewnętrzny lub uwierzytelniony użytkownik** | **SSRF** — skanowanie sieci wewnętrznej (LAN, localhost, Tailscale `100.64.0.0/10`, AWS/GCP metadata `169.254.169.254`), DNS rebinding lub DoS pamięcią przez `POST /api/v1/recipes/import` | Przesłanie spreparowanego URL (`http://127.0.0.1`, `http://169.254.169.254`, `https://jadlonomia.com.evil.tld`), przekierowanie HTTP 302 na zasób lokalny, podmiana wpisu DNS po walidacji, zwrócenie wielkiego pliku binarnego lub XSS w HTML | Wymuszony schemat `https://` i ścisła allowlista hostów (`RECIPE_ALLOWED_DOMAINS`). Własny `DialContext` rozwiązuje DNS, odrzuca IP loopback, RFC1918, link-local, CGNAT `100.64.0.0/10`, multicast/unspecified oraz IPv6 ULA/loopback i łączy się bezpośrednio ze zweryfikowanym IP. Maks. 3 przekierowania (każde re-walidowane), timeout 10 s, limit 2 MB, weryfikacja `Content-Type: text/html`, brak przekazywania nagłówków/ciasteczek klienta, cache URL i limit 20 żądań/godz. per użytkownik. HTML jest wyłącznie parsowany (`goquery`) z limitami długości pól. |
| **Zalogowany użytkownik B** | **IDOR** — odczyt lub modyfikacja list, pozycji, zaproszeń, urządzeń lub strumienia WS użytkownika A | Zgadnięcie lub przechwycenie `list_id` (UUID) i wysłanie żądania do `/sync`, `/changes`, `:from-recipe`, `/devices`, `/invites` lub nasłuch `/ws` | Każdy zasób listy ma jawną tabelę członkostwa (`list_members`). Wszystkie operacje REST (`/sync`, `/changes`, `:from-recipe`, `/lists/{id}/members`) oraz rozgłaszanie WebSocket i FCM filtrują dostęp po stronie serwera względem `user_id` z tokenu urządzenia. |
| **Napastnik sieciowy / złośliwy klient** | **DoS / wyczerpanie zasobów** (pamięć, CPU, dysk RPi Zero 2, powódź połączeń WS, spoofing IP) | Wielkie body JSON, tysiące mutacji lub list/pozycji, powolne połączenia HTTP (Slowloris), nieznane pola JSON, fałszowanie `X-Forwarded-For`, CSWSH na WebSocket | `http.MaxBytesReader` na każdym body, `DisallowUnknownFields`, twarde limity liczby list na konto, pozycji na listę i rozmiaru paczki `/changes`. Timeouts serwera HTTP (`ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout`, `MaxHeaderBytes`). Limit połączeń WS per użytkownik/IP, limit ramki WS, ping/pong 30s/15s, walidacja `Origin` (gdy obecny). `X-Forwarded-For` akceptowany wyłącznie z `TRUSTED_PROXIES`. |
| **Przechwycenie lub wyciek tajemnic** | Wyciek `device_token`, `invite_token`, klucza Firebase lub treści list przez logi / FCM / kontener | Wyciek logów serwera, przekazanie tokenu w query string, podsłuchanie powiadomień push FCM, eskalacja uprawnień w kontenerze | Tokeny wyłącznie w nagłówkach (`Authorization` / `X-WS-Ticket` / jednorazowy ticket z `POST /ws-ticket`), nigdy w URL ani w logach. Powiadomienia FCM (`data`-only) zawierają jedynie ID list i numer wersji — bez nazw produktów. Plik bazy SQLite z uprawnieniami `0600` (tryb WAL). Kontener uruchomiony jako nie-root, `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, brak publikacji portu serwera na hosta. |

---

## 2. Architektura bezpieczeństwa w pigułce

- **Uwierzytelnianie**: brak haseł; jednorazowe zaproszenia z CLI (`192` bity entropii), tokeny urządzeń (`256` bitów entropii), skróty `SHA-256` w SQLite porównywane w stałym czasie; osobny endpoint `POST /api/v1/ws-ticket` (30 s TTL, jednorazowy) dla klientów WebSocket.
- **Autoryzacja**: ścisła weryfikacja członkostwa w `list_members` dla list, pozycji, delty `/sync`, mutacji `/changes`, importu `:from-recipe`, sygnałów WebSocket i pushy FCM. Zaproszenia i urządzenia są izolowane per użytkownik.
- **Walidacja i SQL**: ścisłe dekodowanie JSON (`DisallowUnknownFields` + brak nadmiarowych danych po obiekcie), walidacja kanonicznych UUID i RFC 3339 UTC, wyłącznie zapytania parametryzowane.
- **Nagłówki HTTP**: `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`, `X-Frame-Options: DENY`, brak CORS.
- **Audyt**: strukturalne logi JSON (`slog`) rejestrują `audit_invite_created`, `audit_device_registered`, `audit_device_revoked`, `audit_user_disabled`, `audit_auth_failed`, `audit_recipe_import_rejected` bez zapisywania tajemnic i parametrów query URL.

---

## 3. Lista kontrolna do ręcznej weryfikacji po wdrożeniu

1. **Izolacja portu serwera**: sprawdź z zewnątrz (oraz na hoście przez `ss -tlnp`), że port `11987` serwera Go **nie** nasłuchuje na publicznym interfejsie (`0.0.0.0:11987` nie jest wystawiony na hosta); ruch zewnętrzny wchodzi wyłącznie przez Caddy na `80`/`443`.
2. **TLS i nagłówki**: zweryfikuj `curl -I https://<domena>/api/v1/health` — obecne `Strict-Transport-Security`, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`, brak nagłówków `Access-Control-Allow-Origin`.
3. **Brak tokenów w logach**: wykonaj testowe logowanie (`POST /api/v1/auth/redeem`), wywołanie `/api/v1/me` oraz próbę WS; przeszukaj logi (`docker compose logs server caddy`) pod kątem prefiksów `inv_live_`, `dev_live_`, `wst_` — żaden sekret nie może się pojawić.
4. **Uprawnienia bazy i sekrety**: sprawdź w wolumenie/kontenerze, że plik `/data/shoplist.db` ma prawa `0600`, klucz Firebase jest zamontowany jako `:ro`, a `server` działa jako UID `10001` (nie `root`) z rootfs `ro`.
5. **Test SSRF na żywo**: z ważnym tokenem wyślij `POST /api/v1/recipes/import` z `{"url":"https://127.0.0.1/"}` oraz `{"url":"https://jadlonomia.com.evil.tld/"}` — serwer musi zwrócić `400 INVALID_RECIPE_URL` / `422 UNSUPPORTED_RECIPE_SOURCE` i zapisać zdarzenie `audit_recipe_import_rejected`.
6. **Kopia zapasowa i odtwarzanie**: uruchom `server/scripts/backup.sh`, zweryfikuj integralność kopii (`PRAGMA integrity_check;`) i przetestuj odtworzenie na kopii roboczej.

---

## 4. Znane ograniczenia

- **Brak sprzętowego HSM / KMS**: hashe tokenów opierają się na SHA-256 i losowości `crypto/rand` systemu Linux; unieważnienie urządzenia lub konta natychmiast odcina dostęp.
- **Rate limiter i cache przepisów w pamięci**: liczniki limitów zapytań, blokady błędnych prób oraz cache importu przepisów przechowywane są w pamięci procesu (odpowiednie dla pojedynczej instancji na RPi Zero 2); restart kontenera je zeruje.
- **Kopie zapasowe poza urządzeniem**: skrypt `backup.sh` wykonuje spójny zrzut lokalny SQLite (`.backup`), natomiast szyfrowanie i wysyłkę kopii poza Raspberry Pi należy skonfigurować osobno (np. `restic`/`borg` na zaszyfrowany dysk zdalny).
- **Brak automatycznej rotacji starych tombstone'ów**: usunięte rekordy (`deleted: true`) pozostają w SQLite (parametr `min_available_version` jest przygotowany na przyszłą politykę retencji).
