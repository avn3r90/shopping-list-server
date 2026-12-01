# Kontrakt API — Wspólne Listy Zakupów (Offline-First)

Wersja specyfikacji: `v1`  
Zakres: aplikacja Android (klient offline-first) + samohostowany serwer.

---

## Spis treści

1. [Założenia ogólne i konwencje](#1-założenia-ogólne-i-konwencje)
2. [Model danych](#2-model-danych)
3. [Endpointy REST](#3-endpointy-rest)
   - [Zdrowie serwera](#31-zdrowie-serwera)
   - [Zaproszenia, konta i urządzenia](#32-zaproszenia-konta-i-urządzenia)
   - [Synchronizacja (offline-first)](#33-synchronizacja-offline-first)
   - [Import przepisów i dodawanie na listę](#34-import-przepisów-i-dodawanie-na-listę)
4. [Protokół synchronizacji krok po kroku](#4-protokół-synchronizacji-krok-po-kroku)
   - [Przypadki brzegowe](#45-przypadki-brzegowe)
5. [Komunikacja w czasie rzeczywistym: WebSocket i FCM](#5-komunikacja-w-czasie-rzeczywistym-websocket-i-fcm)
   - [WebSocket (`/ws`)](#51-websocket-ws)
   - [Push FCM (Data Message)](#52-push-fcm-data-message)
   - [Pomijanie autora, grupowanie i treść powiadomień](#53-pomijanie-autora-grupowanie-i-treść-powiadomień)
6. [Kody błędów](#6-kody-błędów)
7. [Otwarte pytania](#7-otwarte-pytania)

---

## 1. Założenia ogólne i konwencje

- **Bazowy prefiks URL**: `https://<twoja-domena>/api/v1` (WebSocket: `wss://<twoja-domena>/api/v1/ws`).
- **Format danych**: `application/json; charset=utf-8`.
- **Autoryzacja**: wszystkie endpointy (poza `/health` oraz `/auth/redeem`) wymagają nagłówka:
  ```http
  Authorization: Bearer <device_token>
  ```
  Token jest przypisany do konkretnego urządzenia (`device_id`) konkretnego użytkownika (`user_id`), więc serwer zawsze zna zarówno autora (`user_id`), jak i urządzenie źródłowe (`device_id`) bez zaufania do pól deklarowanych w ciele żądania.
- **Identyfikatory**: UUID v4 lub v7 (małe litery, format kanoniczny `xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx`). Identyfikatory pozycji (`item.id`), list (`list.id`) i mutacji (`mutation_id`) generuje klient.
- **Znaczniki czasu**: format RFC 3339 w strefie UTC z precyzją co najmniej milisekundową, np. `2026-11-28T15:30:12.450Z`.
- **Wersja synchronizacji (`version`)**: globalna (w ramach instancji/gospodarstwa), ściśle rosnąca liczba całkowita (`int64`, startująca od `1`, gdzie `0` oznacza stan początkowy przed pierwszą zmianą) nadawana **wyłącznie przez serwer** przy każdym zaakceptowanym zapisie.
- **Wspólne gospodarstwo, listy prywatne i stała lista domyślna `"Zakupy"`**:
  - Domyślnie instancja działa w trybie jednego wspólnego gospodarstwa domowego (`HOUSEHOLD_SHARED=true`): wszyscy aktywni użytkownicy zaproszeni na serwer automatycznie współdzielą standardowe listy (`is_private: false`) i widzą siebie w `members`.
  - Klient może utworzyć **listę prywatną** (`is_private: true` w mutacji `list_upsert`), która — nawet w trybie `HOUSEHOLD_SHARED=true` — należy wyłącznie do twórcy i jest widoczna tylko na wszystkich jego własnych urządzeniach (`link_device`). Pozostali domownicy nie dostają jej w `GET /sync`, nie mogą jej modyfikować ani nie otrzymują dla niej powiadomień WS/FCM.
  - Serwer utrzymuje stałą domyślną listę o kanonicznym UUID `00000000-0000-4000-8000-000000000100` (`name: "Zakupy"`, `sort_order: 0`, `is_private: false`). Próba jej usunięcia (`list_delete`) lub ustawienia `is_private: true` jest odrzucana przez serwer kodem `FORBIDDEN`.
- **Automatyczne wygasanie pozostałych list (1 h)**:
  - Pozostałe listy nieprzypięte (`is_pinned: false`) — zarówno współdzielone, jak i prywatne (wszystkie o `id != 00000000-0000-4000-8000-000000000100`) — są automatycznie oznaczane jako usunięte (`deleted: true`, z nowym `version` i `updated_at = now`), jeśli nie mają żadnych aktywnych niewykreślonych pozycji (`deleted = 0 AND checked = 0`) **oraz** od ostatniej aktywności listy lub jakiejkolwiek jej pozycji (w tym usuniętych pozycji) minęła co najmniej 1 godzina (sprawdzane co 5 minut). Listy przypięte (`is_pinned: true`) są chronione przed automatycznym wygaszaniem.
  - Po wygaszeniu serwer wysyła sygnał `sync_available` przez WebSocket (`origin_device_ids: []`) do członków wygaszonych list, bez wysyłania zbędnego pusha FCM.
- **Soft delete**: usunięte listy i pozycje pozostają w bazie serwera jako rekordy z `deleted: true` (tombstones), zaktualizowanym `updated_at` i nową wartością `version`, aby inne urządzenia mogły pobrać informację o usunięciu w delcie.

---

## 2. Model danych

### 2.1. `User` (Domownik)

| Pole | Typ | Opis |
|---|---|---|
| `id` | `uuid` | Identyfikator użytkownika (generowany przez serwer). |
| `display_name` | `string` | Nazwa wyświetlana w UI i powiadomieniach (np. `"Ania"`), 1–40 znaków. |
| `role` | `string` | `"admin"` \| `"member"`. |
| `created_at` | `datetime` | Czas utworzenia konta (UTC). |
| `disabled` | `boolean` | Czy konto zostało zablokowane przez administratora. |

### 2.2. `Device` (Urządzenie użytkownika)

| Pole | Typ | Opis |
|---|---|---|
| `id` | `uuid` | Identyfikator urządzenia (generowany przez serwer). |
| `user_id` | `uuid` | Właściciel urządzenia (`User.id`). |
| `name` | `string` | Czytelna nazwa urządzenia (np. `"Pixel 8 Ani"`), 1–64 znaków. |
| `platform` | `string` | `"android"` (z rezerwą na inne). |
| `token_hash` | `string` | *(tylko po stronie serwera)* Hash tokenu Bearer przypisanego do tego urządzenia. |
| `fcm_token` | `string \| null` | *(tylko po stronie serwera)* Aktualny token rejestracji FCM. |
| `last_seen_at` | `datetime \| null` | Ostatnia aktywność HTTP/WS. |
| `revoked_at` | `datetime \| null` | Jeśli nie-null, token urządzenia jest unieważniony. |

### 2.3. `Invite` (Zaproszenie — rejestracja zamknięta)

| Pole | Typ | Opis |
|---|---|---|
| `id` | `uuid` | Identyfikator zaproszenia. |
| `invite_type` | `string` | `"new_user"` (nowy domownik) \| `"link_device"` (kolejne urządzenie istniejącego użytkownika). |
| `target_user_id` | `uuid \| null` | Dla `"link_device"`: ID użytkownika, do którego zostanie podpięte urządzenie. |
| `role` | `string` | Rola nadawana przy `"new_user"` (`"member"` lub `"admin"`). |
| `token_preview` | `string` | Krótki prefiks/etykieta do wyświetlania na liście (pełny sekret zwracany tylko przy utworzeniu). |
| `created_by` | `uuid` | `User.id` twórcy zaproszenia. |
| `expires_at` | `datetime` | Czas wygaśnięcia zaproszenia. |
| `redeemed_at` | `datetime \| null` | Czas wykorzystania (jednorazowe użycie). |

### 2.4. `ShoppingList` (Lista zakupów)

| Pole | Typ | Opis |
|---|---|---|
| `id` | `uuid` | Identyfikator listy (generowany przez klienta). |
| `name` | `string` | Nazwa listy (np. `"Zakupy codzienne"`), 1–80 znaków. |
| `sort_order` | `int` | Pozycja na liście w UI (domyślnie `0`). |
| `is_private` | `boolean` | Czy lista jest prywatna (domyślnie `false`; widoczna tylko na urządzeniach twórcy). |
| `is_pinned` | `boolean` | Czy lista jest przypięta (domyślnie `false`; chroniona przed automatycznym wygaszaniem po 1 h). |
| `deleted` | `boolean` | Flaga soft delete. |
| `updated_at` | `datetime` | Czas ostatniej modyfikacji (UTC, używany w LWW). |
| `updated_by_user_id` | `uuid` | Kto ostatnio zmodyfikował rekord. |
| `updated_by_device_id` | `uuid` | Z jakiego urządzenia pochodzi ostatnia zaakceptowana zmiana. |
| `version` | `int64` | Wersja serwera przypisana przy ostatnim zaakceptowanym zapisie. |

### 2.5. `ShoppingItem` (Pozycja na liście)

Mapowanie wymagań domenowych na pola JSON:
- `nazwa` -> `name`
- `ilość (tekst)` -> `quantity`
- `zaznaczona` -> `checked`
- `usunięta (soft delete)` -> `deleted`

| Pole | Typ | Opis |
|---|---|---|
| `id` | `uuid` | Identyfikator pozycji (generowany przez klienta). |
| `list_id` | `uuid` | Referencja do `ShoppingList.id`. |
| `name` | `string` | Nazwa produktu (np. `"mleko"`), 1–160 znaków. |
| `quantity` | `string \| null` | Ilość jako tekst dowolny (np. `"2 l"`, `"1 op."`, `"500 g"`). |
| `checked` | `boolean` | Czy pozycja jest zaznaczona/kupiona. |
| `deleted` | `boolean` | Flaga soft delete. |
| `updated_at` | `datetime` | Czas wykonania zmiany na urządzeniu (UTC, klucz porównawczy LWW). |
| `updated_by_user_id` | `uuid` | `User.id` autora ostatniej wygrywającej zmiany. |
| `updated_by_device_id` | `uuid` | `Device.id` urządzenia, które wysłało ostatnią wygrywającą zmianę. |
| `version` | `int64` | Monotoniczna wersja serwera przy ostatnim zaakceptowanym zapisie. |

### 2.6. `IdempotencyRecord` *(wewnętrzny model serwera)*

| Pole | Typ | Opis |
|---|---|---|
| `device_id` | `uuid` | Urządzenie wysyłające mutację (część klucza głównego). |
| `mutation_id` | `uuid` | ID mutacji wygenerowane przez klienta (część klucza głównego). |
| `result_json` | `jsonb` | Zapamiętany wynik pojedynczej mutacji z odpowiedzi `POST /changes`. |
| `created_at` | `datetime` | Czas przetworzenia (do okresowego czyszczenia po okresie retencji, np. 30 dni). |

### 2.7. `RecipeImport` (Struktura przepisu z importu)

| Pole | Typ | Opis |
|---|---|---|
| `source_url` | `string` | Kanoniczny URL źródłowego przepisu. |
| `source_site` | `string` | `"jadlonomia.com"` \| `"aniagotuje.pl"` \| `"kwestiasmaku.com"` \| `"rozkoszny.pl"`. |
| `title` | `string` | Tytuł przepisu. |
| `servings` | `number \| null` | Bazowa liczba porcji (np. `4`, `2.5` lub `null`, jeśli nie da się ustalić liczbowo). |
| `ingredients` | `RecipeIngredient[]` | Lista składników w strukturze umożliwiającej skalowanie po stronie klienta. |

Każdy element `RecipeIngredient`:

| Pole | Typ | Opis |
|---|---|---|
| `qty` | `number \| null` | Ilość liczbowa (np. `250`, `0.5`); `null` dla określeń nieliczbowych (np. `"szczypta"`, `"do smaku"`). |
| `unit` | `string \| null` | Jednostka (np. `"g"`, `"ml"`, `"łyżki"`, `"szt."`) lub `null`. |
| `name` | `string` | Czysta nazwa składnika (np. `"mąka pszenna"`). |
| `note` | `string \| null` | Dodatkowa uwaga/przygotowanie (np. `"przesiana"`, `"2–3 sztuki wg uznania"`). |
| `optional` | `boolean` | Czy składnik jest opcjonalny (`"opcjonalnie"`, `"do podania"`). |
| `group` | `string \| null` | Nazwa sekcji składników (np. `"Ciasto"`, `"Sos"`), `null` gdy brak podziału. |

---

## 3. Endpointy REST

### 3.1. Zdrowie serwera

#### `GET /health`

Endpoint publiczny (bez autoryzacji) do monitoringu i weryfikacji łączności przez klienta.

**Response `200 OK`**
```json
{
  "status": "ok",
  "api_version": "v1",
  "server_time": "2026-11-28T15:30:00.123Z"
}
```

---

### 3.2. Zaproszenia, konta i urządzenia

> **Uwaga o rejestracji zamkniętej**: Brak publicznego endpointu `/register`. Pierwsze konto administratora powstaje podczas inicjalizacji serwera (np. przez komendę CLI serwera generującą pierwszy token zaproszenia). Kolejni domownicy dołączają wyłącznie przez token zaproszenia.

#### `POST /invites`

Tworzy jednorazowe, wygasające zaproszenie dla nowego domownika (`new_user`) lub token podpięcia kolejnego urządzenia do własnego konta (`link_device`).

**Request**
```json
{
  "invite_type": "new_user",
  "role": "member",
  "ttl_seconds": 86400
}
```

**Response `201 Created`**
```json
{
  "invite": {
    "id": "8e1e2b70-4c9b-4f19-a9f8-100000000001",
    "invite_type": "new_user",
    "role": "member",
    "expires_at": "2026-11-29T15:30:00.000Z"
  },
  "invite_token": "inv_live_9f4c2a8b7d1e4c3a9021f8b6d4e2a1c3",
  "invite_uri": "shoplist://invite?token=inv_live_9f4c2a8b7d1e4c3a9021f8b6d4e2a1c3"
}
```

#### `GET /invites`

Zwraca listę aktywnych (niewykorzystanych i niewygasłych) zaproszeń.

**Response `200 OK`**
```json
{
  "invites": [
    {
      "id": "8e1e2b70-4c9b-4f19-a9f8-100000000001",
      "invite_type": "new_user",
      "target_user_id": null,
      "role": "member",
      "token_preview": "inv_live_9f4c...a1c3",
      "created_by": "11111111-1111-4111-8111-111111111111",
      "expires_at": "2026-11-29T15:30:00.000Z"
    }
  ]
}
```

#### `DELETE /invites/{invite_id}`

Unieważnia aktywne zaproszenie.

**Response `204 No Content`** *(puste ciało)*

---

#### `POST /auth/redeem`

Realizuje zaproszenie: tworzy konto (dla `new_user`) oraz rejestruje urządzenie i zwraca jego dedykowany `device_token`. Endpoint publiczny (autoryzowany jednorazowym `invite_token`).

**Request**
```json
{
  "invite_token": "inv_live_9f4c2a8b7d1e4c3a9021f8b6d4e2a1c3",
  "display_name": "Ania",
  "device_name": "Pixel 8 Ani",
  "platform": "android",
  "fcm_token": "eJ9xK...opcjonalny_token_fcm"
}
```
*(Dla `invite_type: "link_device"` pole `display_name` jest ignorowane lub opcjonalne — używana jest nazwa istniejącego użytkownika).*

**Response `201 Created`**
```json
{
  "user": {
    "id": "22222222-2222-4222-8222-222222222222",
    "display_name": "Ania",
    "role": "member"
  },
  "device": {
    "id": "33333333-3333-4333-8333-333333333333",
    "name": "Pixel 8 Ani",
    "platform": "android"
  },
  "device_token": "dev_live_7b3d1f9e5a2c48019d6e3f2a1c8b7d4e5f6a9012"
}
```

---

#### `POST /auth/logout`

Wylogowuje bieżące urządzenie, natychmiast unieważniając powiązany `device_token` (kolejne wywołania zwrócą `401 TOKEN_REVOKED`).

**Response `204 No Content`**

---

#### `POST /ws-ticket`

Wystawia krótkożyjący (30 s), jednorazowy ticket uwierzytelniający dla połączenia WebSocket (alternatywa dla nagłówka `Authorization: Bearer ...`, przekazywana w nagłówku `X-WS-Ticket`).

**Response `201 Created`**
```json
{
  "ticket": "wst_...",
  "expires_at": "2026-11-28T15:30:30.000Z"
}
```

---

#### `GET /me`

Zwraca dane zalogowanego użytkownika, bieżącego urządzenia oraz listę domowników (potrzebną m.in. do wyświetlania nazw autorów lub zarządzania grupą).

**Response `200 OK`**
```json
{
  "user": {
    "id": "22222222-2222-4222-8222-222222222222",
    "display_name": "Ania",
    "role": "member"
  },
  "device": {
    "id": "33333333-3333-4333-8333-333333333333",
    "name": "Pixel 8 Ani",
    "platform": "android",
    "has_fcm_token": true
  },
  "members": [
    {
      "id": "11111111-1111-4111-8111-111111111111",
      "display_name": "Tomek",
      "role": "admin"
    },
    {
      "id": "22222222-2222-4222-8222-222222222222",
      "display_name": "Ania",
      "role": "member"
    }
  ]
}
```

---

#### `GET /devices`

Zwraca listę urządzeń bieżącego użytkownika (administrator może zobaczyć wszystkie urządzenia w grupie).

**Response `200 OK`**
```json
{
  "devices": [
    {
      "id": "33333333-3333-4333-8333-333333333333",
      "user_id": "22222222-2222-4222-8222-222222222222",
      "name": "Pixel 8 Ani",
      "platform": "android",
      "has_fcm_token": true,
      "last_seen_at": "2026-11-28T15:28:10.000Z",
      "current": true
    }
  ]
}
```

#### `PUT /devices/current/fcm-token`

Rejestruje lub aktualizuje token FCM dla urządzenia powiązanego z bieżącym `device_token`. Wywoływane przez klienta po starcie aplikacji oraz w `FirebaseMessagingService.onNewToken()`. Operacja idempotentna.

**Request**
```json
{
  "fcm_token": "fM3kL9z...nowy_token_fcm"
}
```

**Response `200 OK`**
```json
{
  "device_id": "33333333-3333-4333-8333-333333333333",
  "fcm_registered": true,
  "updated_at": "2026-11-28T15:30:05.000Z"
}
```

#### `DELETE /devices/current/fcm-token`

Wyrejestrowuje token FCM (np. przy wyciszeniu lub wylogowaniu bez unieważniania samego tokenu sesji).

**Response `204 No Content`**

#### `DELETE /devices/{device_id}`

Unieważnia `device_token` wskazanego urządzenia (np. zgubiony telefon). Użytkownik może odwołać własne urządzenie; administrator — dowolne.

**Response `204 No Content`**

---

### 3.3. Synchronizacja (offline-first)

#### `GET /sync?since=<wersja>&limit=<opcjonalnie>`

Zwraca przyrost zmian (delta) o `version > since` w porządku rosnącym `version`.
- `since` (wymagane, `int64 >= 0`): ostatnia w pełni zaaplikowana przez klienta `version` (przy pierwszym uruchomieniu `since=0`).
- `limit` (opcjonalne, domyślnie `500`, maks. `2000`): maksymalna łączna liczba rekordów (`lists + items`) w jednej stronie odpowiedzi.

Aby uniknąć niespójności przy paginacji w trakcie napływu nowych zmian, serwer utrwala górną granicę migawki (`snapshot_version`), a pole `current_version` wskazuje najnowszą wersję serwera w chwili zakończenia zapytania (lub `next_since` dla kolejnej strony).

**Response `200 OK`**
```json
{
  "since": 40,
  "next_since": 42,
  "current_version": 42,
  "has_more": false,
  "server_time": "2026-11-28T15:32:00.100Z",
  "members": [
    {
      "id": "22222222-2222-4222-8222-222222222222",
      "display_name": "Ania"
    }
  ],
  "lists": [
    {
      "id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
      "name": "Zakupy sobotnie",
      "sort_order": 0,
      "is_private": false,
      "is_pinned": false,
      "deleted": false,
      "updated_at": "2026-11-28T15:31:00.000Z",
      "updated_by_user_id": "22222222-2222-4222-8222-222222222222",
      "updated_by_device_id": "33333333-3333-4333-8333-333333333333",
      "version": 41
    }
  ],
  "items": [
    {
      "id": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
      "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
      "name": "mleko",
      "quantity": "2 l",
      "checked": false,
      "deleted": false,
      "updated_at": "2026-11-28T15:31:45.210Z",
      "updated_by_user_id": "22222222-2222-4222-8222-222222222222",
      "updated_by_device_id": "33333333-3333-4333-8333-333333333333",
      "version": 42
    }
  ]
}
```
*Wskazówka*: Pole `members` w `/sync` pozwala klientowi odświeżyć słownik `user_id -> display_name` (np. gdy dołączył nowy domownik) bez dodatkowego wywołania `GET /me` przed zbudowaniem powiadomienia typu `"Ania dodała: mleko"`.

---

#### `POST /changes`

Przesyła paczkę lokalnych mutacji wykonanych offline/online. Serwer przetwarza mutacje w kolejności w tablicy w ramach transakcji (lub atomowo per mutacja przy zachowaniu porządku), egzekwuje idempotencję przez `mutation_id` oraz rozstrzyga konflikty metodą **last-write-wins (LWW)** na poziomie pojedynczej encji (`ShoppingList` lub `ShoppingItem`).

**Obsługiwane typy mutacji (`type`)**:
- `list_upsert` — utworzenie lub aktualizacja listy (`name`, `sort_order`, opcjonalnie `is_private` typu `boolean` — przy utworzeniu domyślnie `false`; pominięcie `is_private` przy edycji istniejącej listy zachowuje jej dotychczasową widoczność; próba zmiany `is_private` po utworzeniu jest odrzucana kodem `VALIDATION_ERROR`, a ustawienie `is_private: true` dla domyślnej listy `"Zakupy"` kodem `FORBIDDEN`; opcjonalnie `is_pinned` typu `boolean` — przy utworzeniu domyślnie `false`, przy edycji pominięcie zachowuje dotychczasową wartość, a podanie `true`/`false` przypina lub odpina listę; `deleted: false`).
- `list_delete` — soft delete listy (`deleted: true`).
- `item_upsert` — utworzenie lub pełna aktualizacja pozycji (`list_id`, `name`, `quantity`, `checked`, `deleted: false`).
- `item_delete` — soft delete pozycji (`list_id`, `deleted: true`).

> **Dlaczego pełny stan pozycji w `item_upsert`?**  
> Przy LWW na poziomie pozycji każda mutacja `item_upsert` niesie komplet pól (`name`, `quantity`, `checked`, `deleted: false`), dzięki czemu serwer i inne urządzenia zawsze mają jednoznaczny obraz wygrywającego rekordu bez składania częściowych patchy.

**Request**
```json
{
  "mutations": [
    {
      "mutation_id": "c1111111-1111-4111-8111-111111111111",
      "type": "item_upsert",
      "entity_id": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
      "updated_at": "2026-11-28T15:31:45.210Z",
      "payload": {
        "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
        "name": "mleko",
        "quantity": "2 l",
        "checked": false
      }
    },
    {
      "mutation_id": "c2222222-2222-4222-8222-222222222222",
      "type": "item_delete",
      "entity_id": "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
      "updated_at": "2026-11-28T15:31:50.000Z",
      "payload": {
        "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
      }
    }
  ]
}
```

**Response `200 OK`**
```json
{
  "current_version": 44,
  "server_time": "2026-11-28T15:32:01.050Z",
  "results": [
    {
      "mutation_id": "c1111111-1111-4111-8111-111111111111",
      "entity_id": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
      "status": "applied",
      "version": 43,
      "record": {
        "id": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
        "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
        "name": "mleko",
        "quantity": "2 l",
        "checked": false,
        "deleted": false,
        "updated_at": "2026-11-28T15:31:45.210Z",
        "updated_by_user_id": "22222222-2222-4222-8222-222222222222",
        "updated_by_device_id": "33333333-3333-4333-8333-333333333333",
        "version": 43
      }
    },
    {
      "mutation_id": "c2222222-2222-4222-8222-222222222222",
      "entity_id": "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
      "status": "conflict_lost",
      "version": 40,
      "record": {
        "id": "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
        "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
        "name": "chleb żytni",
        "quantity": "1 szt.",
        "checked": true,
        "deleted": false,
        "updated_at": "2026-11-28T15:31:55.400Z",
        "updated_by_user_id": "11111111-1111-4111-8111-111111111111",
        "updated_by_device_id": "44444444-4444-4444-8444-444444444444",
        "version": 40
      }
    }
  ]
}
```

**Możliwe wartości `results[].status`**:
- `"applied"` — mutacja wygrała LWW (lub utworzyła nowy rekord) i została zapisana pod nową wersją `version`.
- `"already_applied"` — `mutation_id` był już wcześniej przetworzony dla tego `device_id` (zwracany jest pierwotny wynik bez ponownego zapisu i bez podbijania `version`).
- `"conflict_lost"` — na serwerze istnieje już nowsza modyfikacja tej samej encji; zwracany `record` zawiera aktualny stan wygrywający do nadpisania lokalnej bazy klienta.
- `"rejected"` — błąd semantyczny konkretnej mutacji (np. nieistniejąca lub usunięta lista docelowa `LIST_NOT_FOUND` / `LIST_DELETED`, niepoprawne dane walidacji); towarzyszy mu pole `"error": { "code": "...", "message": "..." }`.

---

### 3.4. Import przepisów i dodawanie na listę

#### `POST /recipes/import`

Pobiera publiczny przepis z `jadlonomia.com`, `aniagotuje.pl`, `kwestiasmaku.com` lub `rozkoszny.pl`, parsuje go po stronie serwera (JSON-LD + dedykowane selektory HTML dla grup/notatek/opcjonalności) i zwraca ustrukturyzowaną listę składników. Przeliczanie porcji wykonuje aplikacja na Androidzie na podstawie zwróconych pól `servings` i `ingredients[].qty`.

**Request**
```json
{
  "url": "https://www.jadlonomia.com/przepisy/przykladowy-przepis/"
}
```

**Response `200 OK`**
```json
{
  "source_url": "https://www.jadlonomia.com/przepisy/przykladowy-przepis/",
  "source_site": "jadlonomia.com",
  "title": "Kremowa zupa z pieczonej dyni",
  "servings": 4,
  "ingredients": [
    {
      "qty": 1,
      "unit": "kg",
      "name": "dynia hokkaido",
      "note": "pokrojona w kostkę",
      "optional": false,
      "group": "Zupa"
    },
    {
      "qty": 400,
      "unit": "ml",
      "name": "mleko kokosowe",
      "note": null,
      "optional": false,
      "group": "Zupa"
    },
    {
      "qty": 0.5,
      "unit": "łyżeczki",
      "name": "płatki chili",
      "note": null,
      "optional": true,
      "group": "Do podania"
    },
    {
      "qty": null,
      "unit": null,
      "name": "sól i świeżo mielony pieprz",
      "note": "do smaku",
      "optional": false,
      "group": "Zupa"
    }
  ]
}
```

**Zasady bezpieczeństwa (SSRF / walidacja)**:
- Akceptowane wyłącznie schematy `https://` oraz domeny z białej listy: `jadlonomia.com`, `www.jadlonomia.com`, `aniagotuje.pl`, `www.aniagotuje.pl`, `kwestiasmaku.com`, `www.kwestiasmaku.com`, `rozkoszny.pl`, `www.rozkoszny.pl`.
- Zabrania się podążania za przekierowaniami poza białą listę oraz rozwiązywania adresów prywatnych/lokalnych (RFC 1918, loopback, link-local).
- Limit czasu pobrania (np. 10 s) i maksymalny rozmiar strony (np. 5 MB).

---

#### `POST /lists/{id}/items:from-recipe`

Dodaje składniki z zaimportowanego (i ewentualnie przefiltrowanego/scalonego na kliencie) przepisu do wskazanej listy zakupów z zastosowaniem współczynnika skali `scale`. Endpoint gwarantuje idempotencję przez opcjonalne (zalecane) `mutation_id` oraz wykonuje utworzenie listy (opcjonalnie), dodanie nowych pozycji i scalenie z istniejącymi pozycjami atomowo w jednej transakcji serwera.

**Przepływ UI po stronie klienta (wybór listy i nakładające się składniki)**:
1. **Wybór listy docelowej**:
   - Jeśli użytkownik ma **więcej niż 1 aktywną listę** (współdzieloną lub prywatną), klient przed wysłaniem żądania **pyta użytkownika**, do której istniejącej listy dodać składniki, albo czy utworzyć **nową listę o nazwie przepisu** (`recipe.title`).
   - Przy tylko 1 aktywnej liście (np. domyślnej `"Zakupy"`) klient również może zaproponować opcję utworzenia nowej listy o nazwie przepisu obok dodania do bieżącej listy.
   - Gdy użytkownik wybierze nową listę, klient generuje nowe UUID dla `{id}` w ścieżce i dołącza opcjonalny obiekt `create_list` w ciele żądania.
2. **Nakładające się składniki (np. `"Puszka fasoli"` i `"Fasola"`)**:
   - Przed wysłaniem żądania klient porównuje składniki z przepisu (po normalizacji nazw, m.in. odcięciu słów typu `puszka`, `słoik`, `opakowanie`, `szklanka` i sprowadzeniu do wspólnego rdzenia):
     - z istniejącymi, niezaznaczonymi pozycjami (`deleted: false`, `checked: false`) na wybranej liście docelowej, oraz
     - pomiędzy sobą w obrębie tego samego przepisu (np. różne sekcje `group`).
   - Dla każdej wykrytej pary nakładających się składników klient **pyta użytkownika**:
     1. **Czy scalić** pozycję (zamiast dodawać drugą osobną)?
     2. Jeśli tak — **jaką docelową ilość (`quantity`) wpisać** (oraz ewentualnie jaką nazwę `name` zachować).
   - Pozycje scalone z istniejącymi pozycjami na liście trafiają do tablicy `merges` (z pominięciem ich w `recipe.ingredients`), natomiast pozycje scalone wewnątrz samego przepisu mogą użyć opcjonalnego pola `quantity_override` w `recipe.ingredients[]`.

**Request**
```json
{
  "mutation_id": "e1111111-1111-4111-8111-111111111111",
  "scale": 1.5,
  "create_list": null,
  "recipe": {
    "title": "Kremowa zupa z pieczonej dyni",
    "servings": 4,
    "ingredients": [
      {
        "qty": 1,
        "unit": "kg",
        "name": "dynia hokkaido",
        "note": "pokrojona w kostkę",
        "optional": false,
        "group": "Zupa"
      },
      {
        "qty": 400,
        "unit": "ml",
        "name": "mleko kokosowe",
        "note": null,
        "optional": false,
        "group": "Zupa"
      },
      {
        "qty": null,
        "unit": null,
        "name": "sól i świeżo mielony pieprz",
        "note": "do smaku",
        "optional": false,
        "group": "Zupa",
        "quantity_override": null
      }
    ]
  },
  "merges": [
    {
      "existing_item_id": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
      "name": "Fasola",
      "quantity": "1 puszka + 200 g",
      "checked": false,
      "updated_at": "2026-11-29T08:15:00.000Z"
    }
  ]
}
```

**Wariant utworzenia nowej listy o nazwie przepisu** (`create_list != null`):
```json
{
  "mutation_id": "e2222222-2222-4222-8222-222222222222",
  "scale": 1.0,
  "create_list": {
    "name": "Kremowa zupa z pieczonej dyni",
    "sort_order": 1,
    "is_private": false
  },
  "recipe": {
    "title": "Kremowa zupa z pieczonej dyni",
    "servings": 4,
    "ingredients": [
      {
        "qty": 1,
        "unit": "kg",
        "name": "dynia hokkaido",
        "note": "pokrojona w kostkę",
        "optional": false,
        "group": "Zupa"
      }
    ]
  },
  "merges": []
}
```

**Reguły po stronie serwera**:
- `create_list` (opcjonalne): jeśli podane i lista `{id}` jeszcze nie istnieje, serwer tworzy ją w tej samej transakcji (odmawia kodem `VALIDATION_ERROR`, jeśli `create_list.name` jest puste; jeśli lista `{id}` już istnieje, zwraca `409 LIST_ALREADY_EXISTS` przy braku pasującego `mutation_id`). Nowa lista podlega standardowej regule 3-godzinnego wygasania po wykreśleniu wszystkich pozycji. W odpowiedzi pole `created_list` zawiera utworzony obiekt `ShoppingList` (lub `null`, gdy dodawano do istniejącej listy).
- `scale` musi być `> 0` (np. zakres `0.05` – `100`).
- Dla każdego elementu `recipe.ingredients[]`:
  - Jeśli podano niepuste `quantity_override` (np. po scaleniu składników wewnątrz przepisu przez użytkownika): `quantity = quantity_override`.
  - W przeciwnym razie, jeśli `qty != null`: `scaled = qty * scale`, formatowane czytelnie jako tekst do pola `quantity` (np. `1.5 kg`, `600 ml`; wartości całkowite bez `.0`).
  - Jeśli `qty == null`: `quantity` przyjmuje `note` (np. `"do smaku"`) lub `null`, jeśli `note == null`.
- Dla każdego elementu `merges[]`:
  - Serwer aktualizuje istniejącą pozycję `existing_item_id` na liście `{id}` zgodnie z regułą **LWW** (porównanie `merges[].updated_at` z `current.updated_at` pozycji na serwerze).
  - Jeśli pozycja na serwerze ma nowszy `updated_at`, wynik dla tego scalenia ma status `"conflict_lost"` i zwraca aktualny rekord serwera; jeśli lista lub pozycja została usunięta, status `"rejected"` (`NOT_FOUND` / `LIST_DELETED`).
- Wszystkie utworzone i scalone pozycje (oraz ewentualna nowa lista) dostają `updated_by_user_id` i `updated_by_device_id` z bieżącego tokenu oraz monotonicznie rosnące numery `version`. Serwer wysyła sygnał zmiany do innych urządzeń (z pominięciem `device_id` autora).

**Response `201 Created`** *(lub `200 OK` przy idempotentnym powtórzeniu tego samego `mutation_id`)*
```json
{
  "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  "current_version": 48,
  "created_list": null,
  "created_items": [
    {
      "id": "f1111111-1111-4111-8111-111111111111",
      "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
      "name": "dynia hokkaido",
      "quantity": "1.5 kg",
      "checked": false,
      "deleted": false,
      "updated_at": "2026-11-28T15:35:00.000Z",
      "updated_by_user_id": "22222222-2222-4222-8222-222222222222",
      "updated_by_device_id": "33333333-3333-4333-8333-333333333333",
      "version": 45
    },
    {
      "id": "f2222222-2222-4222-8222-222222222222",
      "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
      "name": "mleko kokosowe",
      "quantity": "600 ml",
      "checked": false,
      "deleted": false,
      "updated_at": "2026-11-28T15:35:00.000Z",
      "updated_by_user_id": "22222222-2222-4222-8222-222222222222",
      "updated_by_device_id": "33333333-3333-4333-8333-333333333333",
      "version": 46
    },
    {
      "id": "f3333333-3333-4333-8333-333333333333",
      "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
      "name": "sól i świeżo mielony pieprz",
      "quantity": "do smaku",
      "checked": false,
      "deleted": false,
      "updated_at": "2026-11-28T15:35:00.000Z",
      "updated_by_user_id": "22222222-2222-4222-8222-222222222222",
      "updated_by_device_id": "33333333-3333-4333-8333-333333333333",
      "version": 47
    }
  ],
  "merge_results": [
    {
      "existing_item_id": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
      "status": "applied",
      "version": 48,
      "record": {
        "id": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
        "list_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
        "name": "Fasola",
        "quantity": "1 puszka + 200 g",
        "checked": false,
        "deleted": false,
        "updated_at": "2026-11-29T08:15:00.000Z",
        "updated_by_user_id": "22222222-2222-4222-8222-222222222222",
        "updated_by_device_id": "33333333-3333-4333-8333-333333333333",
        "version": 48
      }
    }
  ]
}
```

---

## 4. Protokół synchronizacji krok po kroku

Klient przechowuje w lokalnej bazie (np. Room/SQLite):
1. Tabele stanów: `lists`, `items`, `members`.
2. Kolejkę zmian wychodzących (`outbox_mutations`) z kolejnymi mutacjami utworzonymi przez użytkownika.
3. Kursor synchronizacji `last_synced_version` (początkowo `0`).

### 4.1. Pierwsze uruchomienie (Bootstrap)

1. Po zrealizowaniu zaproszenia (`POST /auth/redeem`) klient ma `last_synced_version = 0`.
2. Wywołuje `GET /sync?since=0` (w pętli dopóki `has_more == true`, przekazując `since = next_since`).
3. W lokalnej transakcji zapisuje otrzymane `members`, `lists`, `items` (zapisuje też rekordy z `deleted: true` lub ignoruje w UI, zachowując lokalną spójność) oraz ustawia `last_synced_version = current_version`.

### 4.2. Praca offline i kolejkowanie mutacji

1. Użytkownik dodaje, edytuje, zaznacza lub usuwa pozycję (albo listę) — działa to natychmiast na lokalnej bazie bez oczekiwania na sieć.
2. Klient w jednej lokalnej transakcji:
   - aktualizuje lokalny rekord w `items`/`lists` (ustawia `updated_at = now_utc()`, oznacza flagą `pending_sync = true` lub trzyma w outboxie);
   - dopisuje wpis do `outbox_mutations` z nowym `mutation_id` (UUID), `entity_id`, `type`, `updated_at` oraz pełnym `payload`.
3. Jeśli dla tej samej encji w outboxie czekają jeszcze niewysłane mutacje, klient może je wysłać po kolei albo lokalnie skompaktować (patrz p. 4.5.3).

### 4.3. Cykl synchronizacji (Push -> Pull)

Zawsze obowiązuje kolejność **najpierw Push (`POST /changes`), potem Pull (`GET /sync`)**:

1. **Push**: Jeśli `outbox_mutations` jest niepusta, klient wysyła paczkę (np. do 100 mutacji) na `POST /changes`.
2. Dla każdej pozycji w `results`:
   - `applied` lub `already_applied`: usuwa mutację z `outbox_mutations`; aktualizuje lokalny rekord o `version` i `record` z odpowiedzi (o ile w międzyczasie użytkownik nie wykonał lokalnie kolejnej nowszej edycji w outboxie!).
   - `conflict_lost`: usuwa mutację z `outbox_mutations` i nadpisuje lokalny rekord wygrywającym `record` z serwera.
   - `rejected`: usuwa mutację z `outbox_mutations` i przywraca stan spójny z serwerem (lub oznacza błąd użytkownikowi, np. gdy lista została usunięta).
3. **Pull**: Klient wywołuje `GET /sync?since=<last_synced_version>`.
4. Dla każdego pobranego rekordu w `lists` i `items`:
   - Jeśli dla tego `entity_id` nadal istnieje niewysłana mutacja w `outbox_mutations` (bo użytkownik edytował coś podczas trwania żądania `/sync`), klient **nie nadpisuje** widoku roboczego nowszą lokalną zmianą dopóki nie wyśle outboxa (albo porównuje `updated_at` zgodnie z tą samą regułą LWW).
   - W przeciwnym razie zapisuje rekord z serwera do lokalnej bazy.
5. Aktualizuje `last_synced_version = next_since` (lub `current_version` gdy `has_more == false`). Jeśli `has_more == true`, powtarza krok 3.

### 4.4. Wyzwalacze synchronizacji

Klient uruchamia cykl Push -> Pull w następujących sytuacjach:
- natychmiast po mutacji użytkownika (z krótkim debounce, np. 200–500 ms), jeśli jest sieć;
- po powrocie łączności z siecią (Android `ConnectivityManager` / `WorkManager`);
- po nawiązaniu lub odzyskaniu połączenia WebSocket `/ws`;
- po otrzymaniu sygnału z WebSocket lub wiadomości FCM w tle;
- przy przejściu aplikacji na pierwszy plan (onResume / foreground).

---

### 4.5. Przypadki brzegowe

#### 1. Jednoczesne usunięcie vs edycja pozycji (oba warianty czasowe)

Zakładamy **LWW na poziomie całej pozycji** porównujące parę `(updated_at, device_id)` (szczegóły remisu niżej):
- **Wariant A — usunięcie jest nowsze niż edycja** (`delete.updated_at > edit.updated_at`):
  - Przykład: Ania offline o `10:00:00` zmienia ilość `mleko` na `3 l`; Tomek o `10:01:00` usuwa `mleko` i synchronizuje jako pierwszy (`deleted: true, version: 50`).
  - Gdy Ania wraca online i wysyła `item_upsert` z `updated_at = 10:00:00`, serwer porównuje `10:00:00 < 10:01:00`, zwraca `status: "conflict_lost"` oraz wygrywający rekord z `deleted: true`.
  - Klient Ani usuwa mutację z outboxa i ustawia `deleted: true` lokalnie — pozycja znika z listy.
- **Wariant B — edycja jest nowsza niż usunięcie** (`edit.updated_at > delete.updated_at`):
  - Przykład: Tomek offline o `10:00:00` usuwa `mleko` i synchronizuje (`deleted: true, version: 50`). Ania offline o `10:01:00` edytuje `mleko` (np. zmienia ilość na `3 l` lub odznacza) i wysyła `item_upsert` z `updated_at = 10:01:00`.
  - Ponieważ usunięcie jest soft delete (`deleted: true`), rekord istnieje w bazie serwera. Serwer porównuje `10:01:00 > 10:00:00` — edycja Ani wygrywa, ustawia `deleted: false`, przypisuje `version: 51` i pozycja zostaje **przywrócona** na liście u wszystkich domowników (w tym u Tomka przy kolejnym `/sync`).
- **Wariant C — usunięcie pozycji, która nigdy nie istniała na serwerze**:
  - Jeśli mimo braku kompaktowania klient wyśle `item_delete` dla nieznanego `entity_id`, serwer (jeśli podano prawidłowy `list_id`) tworzy rekord tombstone (`deleted: true`, minimalne `name: ""`) i zwraca `applied` — dzięki temu spóźniona mutacja z tym samym `entity_id` zostanie poprawnie rozsądzona przez LWW.

#### 2. Powtórzone mutacje / idempotencja

- Klient wysyła `POST /changes` z `mutation_id = M1`, ale połączenie zrywa się po zapisie na serwerze, zanim dotrze odpowiedź HTTP `200`.
- Klient ponawia wysyłkę z tym samym `mutation_id = M1` i tym samym `device_token`.
- Serwer przed wykonaniem mutacji sprawdza klucz `(device_id, mutation_id)` w tabeli `idempotency_records`.
- Ponieważ wpis istnieje:
  - nie wykonuje zapisu ponownie,
  - nie podbija globalnego `version`,
  - nie generuje powtórnych sygnałów WS/FCM,
  - zwraca zapamiętany wynik ze zmienionym statusem `"already_applied"` (oraz pierwotnymi polami `version` i `record`).
- **Częściowa paczka**: jeśli w paczce `[M1, M2, M3]` tylko `M1` było wcześniej zapisane, a `M2`, `M3` są nowe, serwer dla `M1` zwraca `"already_applied"`, a `M2` i `M3` przetwarza normalnie.

#### 3. Utworzenie i usunięcie tej samej pozycji offline przed pierwszym syncem

- Klient dodaje pozycję `P1` offline (`item_upsert`), po czym minutę później jeszcze offline ją usuwa (`item_delete`).
- **Zalecane na kliencie**: jeśli pierwsza mutacja `item_upsert` jeszcze nie opuściła outboxa, klient może skompaktować obie mutacje w outboxie i nie wysyłać nic (albo wysłać samo `item_delete`).
- Jeśli wyśle obie mutacje w jednej paczce `POST /changes`, serwer przetworzy `item_upsert` a potem `item_delete`, zostawiając tombstone `deleted: true`.

#### 4. Dryf zegara klienta (Clock Skew) i remisy timestampów

- **Remis** (`incoming.updated_at == current.updated_at`): porównywane są deterministycznie `device_id` (leksykograficznie jako UUID string: większy wygrywa). Jeśli to samo urządzenie wysłało dwie różne mutacje z identycznym timestampem, wygrywa późniejsza w kolejności przetworzenia (`mutation_id` lub kolejność w paczce).
- **Zegar wybiegający w przyszłość**: jeśli `incoming.updated_at > server_time + 5 min`, serwer przycina (clamp) zapisywany `updated_at` do `server_time` (lub odrzuca skrajnie błędny czas powyżej np. 24h kodem `INVALID_TIMESTAMP`), żeby jedno urządzenie z przestawionym zegarem nie blokowało edycji pozostałych domowników na długie dni.

#### 5. Mutacja pozycji na liście, która została usunięta

- Ania offline dodaje pozycję do listy `L1`. W międzyczasie Tomek usuwa listę `L1` (`list_delete`, `deleted: true`).
- Gdy Ania wysyła `item_upsert` dla `list_id = L1`, serwer sprawdza stan listy `L1`: jeśli `L1.deleted == true`, mutacja dostaje `status: "rejected"` z kodem `LIST_DELETED` (chyba że w tej samej paczce jest nowszy `list_upsert` przywracający `L1`).

#### 6. Równoległa edycja podczas trwania synchronizacji

- Jeśli użytkownik edytuje pozycję lokalnie w trakcie trwającego `GET /sync`, wywołanie `POST /changes` musi odbyć się po zakończeniu bieżącego cyklu, a wynik `GET /sync` nie może skasować oczekujących wpisów z `outbox_mutations`. Najbezpieczniej serializować pętlę sync w jednym workerze/aktorze po stronie klienta.

#### 7. Przestarzały kursor `since` (gdy wdrożone zostanie czyszczenie starych tombstone'ów)

- Jeśli serwer usuwa rekordy `deleted: true` starsze niż np. 90 dni (poniżej `min_available_version`), a klient wyśle `GET /sync?since=<wartość < min_available_version>`, serwer zwraca HTTP `410 Gone` z kodem `SYNC_RESET_REQUIRED`. Klient czyści lokalny cache zsynchronizowanych danych (zachowując ewentualne niewysłane mutacje z outboxa) i wykonuje `GET /sync?since=0`.

---

## 5. Komunikacja w czasie rzeczywistym: WebSocket i FCM

Zarówno WebSocket, jak i FCM służą wyłącznie jako **lekki sygnał wybudzający** informujący, że na serwerze pojawiły się zmiany do pobrania. Pełna treść zmian pobierana jest zawsze przez `GET /sync?since=<local_version>`.

### 5.1. WebSocket (`/ws`)

- **Endpoint**: `wss://<twoja-domena>/api/v1/ws`
- **Autoryzacja**: nagłówek `Authorization: Bearer <device_token>` podczas handshake HTTP Upgrade *(nie w parametrze query URL, aby token nie trafiał do logów reverse proxy)*.
- **Żywotność**: serwer wysyła ramki kontrolne WebSocket `Ping` co 30 s; brak `Pong` przez 15 s zamyka gniazdo. Klient przy zerwaniu połączenia wznawia je z exponential backoff (np. 1 s, 2 s, 4 s, ..., maks. 60 s) i po każdym ponownym połączeniu wywołuje `GET /sync`.

**Format wiadomości serwer -> klient (`sync_available`)**:
```json
{
  "type": "sync_available",
  "version": 47,
  "origin_device_ids": [
    "33333333-3333-4333-8333-333333333333"
  ],
  "server_time": "2026-11-28T15:35:05.000Z"
}
```
- `version`: najnowsza wersja dostępna na serwerze.
- `origin_device_ids`: lista `device_id`, które wywołały zmiany w tym sygnale (zwykle 1 element; pusta tablica `[]` dla zmian systemowych, takich jak automatyczne wygaszenie listy po 3 h).

**Opcjonalna wiadomość klient -> serwer (`ack` / utrzymanie stanu)**:
Klient nie musi wysyłać mutacji przez WS (wszystkie zapisy idą przez `POST /changes`). Może wysłać opcjonalne potwierdzenie lub standardowe ramki `Pong`.

---

### 5.2. Push FCM (Data Message)

Gdy aplikacja jest w tle (brak aktywnego, żywego połączenia WS dla danego `device_id` albo połączenie WS zostało zamknięte), serwer wysyła do FCM **wyłącznie wiadomość danych (`data` message)** — bez sekcji `notification`, aby Android nie wyświetlił pustego/nieprzefiltrowanego powiadomienia zanim aplikacja pobierze deltę.

**Payload wysyłany przez serwer do FCM HTTP v1 API**:
```json
{
  "message": {
    "token": "fM3kL9z...token_fcm_urzadzenia_odbiorcy",
    "android": {
      "priority": "high",
      "collapse_key": "sync_available",
      "ttl": "86400s"
    },
    "data": {
      "type": "sync_available",
      "version": "47",
      "origin_device_ids": "33333333-3333-4333-8333-333333333333",
      "server_time": "2026-11-28T15:35:05.000Z"
    }
  }
}
```
*(Uwaga: w FCM wartości w obiekcie `data` muszą być typu `string`; przy wielu `origin_device_ids` można je rozdzielić przecinkiem).*

---

### 5.3. Pomijanie autora, grupowanie i treść powiadomień

#### 1. Autor zmiany nie dostaje powiadomienia o własnej zmianie
- **Po stronie serwera**:
  - Przy rozsyłaniu sygnału WS: serwer nie wysyła `sync_available` na sesję WS należącą do `device_id`, jeśli jedynym autorem zmian w tym oknie jest to właśnie `device_id`.
  - Przy wysyłce FCM: serwer **nie wysyła** pusha FCM na `device_id`, które było jedynym źródłem zmian w danym oknie grupowania. (Jeżeli ten sam użytkownik ma **drugie** urządzenie, np. tablet z innym `device_id`, drugie urządzenie dostanie sygnał synchronizacji).
- **Po stronie klienta (dodatkowe zabezpieczenie)**:
  - Gdy klient odbierze FCM w tle i pobierze deltę `GET /sync?since=<local_version>`, filtruje zmiany pod kątem powiadomień UI, odrzucając rekordy gdzie `updated_by_device_id == my_device_id`.
  - Jeśli po odfiltrowaniu własnych zmian nie zostają żadne cudze zmiany (np. użytkownik dodał coś i jednocześnie inne urządzenie w oknie nic nie zmieniło), lokalna baza jest zaktualizowana, ale **nie jest wyświetlane żadne powiadomienie systemowe**.

#### 2. Grupowanie zmian w oknie 5–10 s (serwer + klient)
- **Grupowanie po stronie serwera (FCM debounce)**:
  - Zamiast wysyłać osobny push FCM po każdym dotknięciu ekranu, serwer utrzymuje krótkie okno buforujące (np. **5–10 sekund**, konfigurowalne) dla powiadomień FCM:
    - Pierwsza zmiana otwiera timer okna (np. 7 s).
    - Kolejne zmiany w tym oknie odświeżają `latest_version` i dopisują `device_id` do zbioru `origin_device_ids`.
    - Po upływie okna serwer wysyła **jeden** push FCM do urządzeń odbiorców (pomijając urządzenia, których `device_id` było jedynym w zbiorze `origin_device_ids`).
  - Dla aktywnych klientów na **WebSocket (`/ws`)** okno może być krótsze (np. `300–500 ms` lub natychmiast), aby UI na żywo reagował błyskawicznie.
- **Grupowanie i formatowanie po stronie klienta (Android)**:
  1. `FirebaseMessagingService` odbiera `data` -> uruchamia krótką synchronizację (`GET /sync?since=<last_synced_version>`).
  2. Zwrócone rekordy `items` (gdzie `updated_by_device_id != my_device_id`) grupuje według `updated_by_user_id` i rodzaju zmiany (dodanie/modyfikacja vs odznaczenie/usunięcie, porównując ze stanem przed `GET /sync` w lokalnej bazie):
     - **1 pozycja dodana**: `"Ania dodała: mleko"`
     - **2–3 pozycje dodane**: `"Ania dodała: mleko, chleb, masło"`
     - **Wiele pozycji (np. z przepisu)**: `"Ania dodała: dynia hokkaido, mleko kokosowe i 6 innych"`
     - **Zaznaczenie (`checked: false -> true`)**: `"Ania kupiła: mleko"` (lub `"Ania odznaczyła: mleko"`)
     - **Różni domownicy w jednej delcie**: `InboxStyle` lub osobne wiersze w zgrupowanym powiadomieniu Androida (`setGroup("shopping_updates")`).
  3. Jeśli w ciągu kolejnych 5–10 s napłyną dwie kolejne paczki FCM, klient aktualizuje istniejące powiadomienie (ten sam stały `notification_id` dla danej listy / kanału z `setOnlyAlertOnce(true)` po pierwszym dźwięku), zamiast spamować nowymi banerami.

*(Ważne: przy wygaśnięciu/błędzie `InvalidRegistration` lub `Unregistered` zwróconym przez FCM, serwer usuwa nieaktualny `fcm_token` przy tym urządzeniu).*

---

## 6. Kody błędów

Wszystkie błędy HTTP zwracają jednolitą strukturę JSON:

```json
{
  "error": {
    "code": "INVALID_INVITE_TOKEN",
    "message": "Token zaproszenia wygasł lub został już wykorzystany.",
    "details": {},
    "request_id": "req_01JXYZ..."
  }
}
```

### Katalog kodów błędów

| HTTP | Kod aplikacyjny (`error.code`) | Kiedy występuje |
|---|---|---|
| `400` | `VALIDATION_ERROR` | Niepoprawny JSON, brak wymaganych pól, przekroczona długość tekstu, niepoprawny UUID. |
| `400` | `INVALID_TIMESTAMP` | `updated_at` nie jest prawidłowym RFC 3339 UTC lub przekracza dopuszczalne odchylenie w przyszłość. |
| `400` | `INVALID_SCALE` | `scale <= 0` lub poza dopuszczalnym zakresem w `:from-recipe`. |
| `400` | `INVALID_RECIPE_URL` | Zły format URL albo próba użycia niedozwolonego schematu/hosta (ochrona SSRF). |
| `401` | `UNAUTHORIZED` | Brak nagłówka `Authorization: Bearer ...` lub nieprawidłowy format. |
| `401` | `TOKEN_REVOKED` | `device_token` został unieważniony (`DELETE /devices/{id}`); klient powinien wylogować i poprosić o nowe parowanie. |
| `401` | `INVALID_INVITE_TOKEN` | Token zaproszenia nie istnieje, wygasł lub został już użyty. |
| `403` | `FORBIDDEN` | Brak uprawnień (np. rola `member` próbuje odwołać cudze urządzenie lub wygenerować zaproszenie admina). |
| `403` | `USER_DISABLED` | Konto użytkownika zostało zablokowane. |
| `404` | `NOT_FOUND` | Zasób (np. lista, zaproszenie, urządzenie) nie istnieje. |
| `409` | `LIST_DELETED` | Próba dodania/zmiany pozycji na liście, która ma `deleted: true` (w `from-recipe` lub w `results[].error` w `POST /changes`). |
| `409` | `LIST_ALREADY_EXISTS` | Próba użycia `create_list` w `:from-recipe` dla `{id}` listy, która już istnieje na serwerze. |
| `410` | `SYNC_RESET_REQUIRED` | Parametr `since` w `GET /sync` jest starszy niż najstarsza dostępna historia na serwerze; wymagany pełny re-sync od `since=0`. |
| `422` | `UNSUPPORTED_RECIPE_SOURCE` | Domena URL nie należy do obsługiwanych źródeł (`jadlonomia.com`, `aniagotuje.pl`, `kwestiasmaku.com`, `rozkoszny.pl`). |
| `422` | `RECIPE_PARSE_FAILED` | Strona została pobrana, ale nie udało się wyodrębnić struktury przepisu (zmiana HTML źródła lub link nie jest przepisem). |
| `429` | `RATE_LIMITED` | Zbyt wiele żądań w krótkim czasie (np. próby zgadywania tokenu zaproszenia lub masowy import przepisów). Nagłówek `Retry-After` wskazuje czas oczekiwania. |
| `502` | `RECIPE_FETCH_FAILED` | Serwer źródłowy (`jadlonomia.com` / `aniagotuje.pl` / `kwestiasmaku.com` / `rozkoszny.pl`) zwrócił błąd HTTP, timeout lub był nieosiągalny. |
| `500` | `INTERNAL_ERROR` | Nieoczekiwany błąd wewnętrzny serwera. |

---

## 7. Otwarte pytania

Zamiast przyjmować arbitralne założenia przed pisaniem kodu, poniżej lista decyzji do doprecyzowania:

1. **Jedna wspólna grupa czy wiele gospodarstw?** *(Rozstrzygnięte)*  
   Domyślnie jedna instancja obsługuje jedno wspólne gospodarstwo domowe (`HOUSEHOLD_SHARED=true`, a stała lista `"Zakupy"` `00000000-0000-4000-8000-000000000100` jest zawsze aktywna). Opcjonalnie zmienna `HOUSEHOLD_SHARED=false` włącza ścisłą izolację per lista (`list_members`).

2. **Bootstrap pierwszego administratora i uprawnienia do zapraszania:**  
   - Czy pierwszy użytkownik (`admin`) ma być tworzony przez jednorazowy skrypt/komendę CLI serwera (np. `./server init-invite`), czy zmienną środowiskową przy pierwszym starcie?  
   - Czy zaproszenia dla nowych osób może tworzyć tylko `admin`, czy każdy domownik (`member`)?

3. **Odzyskiwanie dostępu po utracie/zmianie telefonu:**  
   W kontrakcie przyjęto brak haseł (parowanie kolejnego urządzenia przez `link_device` z istniejącego urządzenia lub zaproszenie od admina). Czy to wystarczy, czy potrzebujesz jednak logowania hasłem/PIN-em na wypadek utraty jedynego urządzenia?

4. **Konflikt „usunięcie vs edycja” w LWW:**  
   Przy ścisłym LWW na poziomie pozycji, jeśli Tomek usunie `mleko` o `10:00`, a Ania offline edytuje `mleko` o `10:01`, pozycja zostanie przywrócona (`deleted: false`). Czy takie zachowanie jest oczekiwane, czy wolałbyś regułę „usunięcie zawsze wygrywa” (tombstone nieodwracalny)?

5. **LWW na poziomie całej pozycji vs per-pole (np. ilość vs zaznaczenie):**  
   Jeśli Ania offline zmieni ilość `mleko` z `1 l` na `2 l`, a Tomek równocześnie odznaczy `mleko` jako kupione, LWW na poziomie całej pozycji spowoduje, że wygrywająca operacja nadpisze drugą zmianę. Czy na ten etap wystarczy LWW na poziomie całej pozycji (zgodnie z wymaganiem), czy rozważać w przyszłości rozbicie np. `checked_updated_at`?

6. **Dodawanie z przepisu (`:from-recipe`) — wybór listy, scalanie duplikatów i zakresy ilości:**  
   - *(Rozstrzygnięte)* Gdy aktywna jest więcej niż 1 lista, klient pyta użytkownika, do której listy dodać składniki lub czy utworzyć nową listę o nazwie przepisu (`create_list`). Przy nakładających się składnikach (np. `"Puszka Fasoli"` i `"Fasola"`) klient pyta, czy scalić pozycję oraz jaką docelową ilość wpisać (`merges[]` / `quantity_override`).
   - Jak traktować zakresy ilościowe spotykane na blogach (np. `2–3 ząbki czosnku` albo `1–2 łyżki`)? W obecnej specyfikacji trafiają np. jako `qty: 2, note: "2–3 ząbki"` lub `qty: null`; alternatywą jest dodanie opcjonalnego pola `qty_max`.  
   - Czy uwagi ze składników (`note`, np. `"przesiana"`, `"do smaku"`) mają przy dodawaniu na listę trafiać do nazwy (`"mąka pszenna (przesiana)"`), do pola `quantity`, czy być pomijane/konfigurowalne?

7. **Praca z przepisem offline po wcześniejszym imporcie:**  
   Jeśli użytkownik zaimportuje przepis online (`POST /recipes/import`), ale naciśnie „Dodaj do listy” już bez sieci, czy klient ma kolejkować `:from-recipe` w outboxie, czy po prostu wygenerować standardowe mutacje `item_upsert` w lokalnej bazie i wysłać przez `POST /changes`? (Wariant z generowaniem lokalnych `item_upsert` na kliencie sprawia, że dodawanie z przepisu działa w 100% offline-first).

8. **Czyszczenie starych pozycji („Wyczyść kupione”) i retencja tombstone'ów:**  
   Czy planujesz akcję zbiorczego usuwania zaznaczonych pozycji (np. jako paczka `item_delete` w `POST /changes`) oraz po jakim czasie serwer może fizycznie usuwać stare rekordy z `deleted: true` (np. po 90 dniach)?

9. **Kanał FCM i zachowanie powiadomień na Androidzie:**  
   Czy preferujesz osobne powiadomienie per lista (np. `"Ania dodała do listy Zakupy sobotnie: mleko"`), czy zwięzłą formę bez nazwy listy (`"Ania dodała: mleko"`), gdy nie ma potrzeby rozróżniania list? Oraz czy powiadomienia mają pojawiać się przy każdej zmianie (dodanie/usunięcie/odznaczenie), czy np. tylko przy dodaniu nowych pozycji (bez hałasu podczas samego odhaczania w sklepie)?
