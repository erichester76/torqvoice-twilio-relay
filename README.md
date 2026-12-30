# TorqVoice Twilio webhook relay

A small durable relay that sits in front of [TorqVoice](https://github.com/erichester76/torqvoice). Twilio posts webhooks here. The relay checks the signature, writes the request to disk, answers Twilio immediately, and keeps retrying delivery to TorqVoice until TorqVoice returns 2xx.

That way inbound SMS, MMS, and Messenger messages are not lost while TorqVoice is down, restarting, or unreachable.

## What TorqVoice actually exposes

Read from Eric's fork (`erichester76/torqvoice`, `main`):

| Twilio event | TorqVoice route | Request | Signature | Response |
| --- | --- | --- | --- | --- |
| Inbound SMS / MMS | `POST /api/webhooks/sms/twilio?org_secret=…` | `application/x-www-form-urlencoded` (`From`, `To`, `Body`, `MessageSid`, `NumMedia`, `MediaUrlN`, …) | `X-Twilio-Signature` checked with the connection Auth Token when one is stored. URL is `NEXT_PUBLIC_APP_URL` + path + query, not the container Host header. | Empty TwiML `<?xml version="1.0" encoding="UTF-8"?><Response/>`. Missing `org_secret` → 400 JSON. Bad secret or signature → 403 JSON. Restore in progress → 503. Handler errors still return empty TwiML 200. |
| Inbound Messenger (via Twilio) | Same SMS route | Same form body. `From` / `To` are `messenger:<id>`. | Same | Same empty TwiML |
| WhatsApp via Twilio (inbound + status on one URL) | `POST /api/webhooks/whatsapp/twilio/{organizationId}?token=…` | Form body. Status receipts have `MessageStatus` / `SmsStatus` and no `Body`. | Same Twilio HMAC, plus optional `token` query | Empty TwiML |
| SMS / Messenger delivery status | **No route today.** Outbound send in `src/lib/sms.ts` does not set `StatusCallback`. | — | — | — |
| Voice / voicemail | **No route today.** | — | — | — |

TorqVoice inbound SMS currently requires `From` and `Body`. An MMS with media and an empty body is accepted (empty TwiML) but not filed. `SmsMessage.providerMsgId` is stored and is **not** unique, so a double delivery becomes two inbox rows.

The relay therefore:

- Publishes the same paths TorqVoice already serves, so Twilio URLs only change host.
- Also accepts status and voice paths listed below, queues them, and forwards them. Until TorqVoice grows those handlers, those items stay pending (TorqVoice will 404) unless you set `FORWARD_STATUS=false` / `FORWARD_VOICE=false` or purge them.

## Architecture

```
Twilio  --HTTPS-->  Traefik (existing)  -->  relay (:8080 on the Traefik Docker network)
                                              |  validate X-Twilio-Signature
                                              |  persist SQLite (WAL, synchronous=FULL)
                                              |  200 + empty TwiML  (or static voice TwiML)
                                              v
                                           queue.db
                                              |
                                              |  re-sign for TorqVoice public URL
                                              v
                                         TorqVoice
```

1. Twilio calls `PUBLIC_BASE_URL` + the TorqVoice path. Traefik terminates TLS and forwards HTTP to the relay container.
2. The relay rebuilds the signed URL from `PUBLIC_BASE_URL`, path, and the raw query string (fragments such as `#rc=1` are not part of the signature). It does **not** use the internal request URL, `Host`, or `X-Forwarded-*`. Those describe the hop from Traefik, not the URL Twilio signed.
3. After a valid signature, the full request is written to SQLite **before** the HTTP response. A crash after the 200 still leaves the row on disk.
4. Twilio gets empty TwiML (messaging) or a static TwiML document (inbound voice) without waiting on TorqVoice.
5. Workers POST the original method, path, query, and raw body to `TORQVOICE_BASE_URL`. Success is any 2xx. Failures retry forever with exponential backoff and full jitter, capped at `BACKOFF_MAX`.
6. Because Twilio signed the **relay** URL, the original `X-Twilio-Signature` would fail TorqVoice's check. The relay recomputes HMAC-SHA1 with the same Auth Token over `TORQVOICE_PUBLIC_URL` + path + query + sorted form fields. `TORQVOICE_PUBLIC_URL` must equal TorqVoice `NEXT_PUBLIC_APP_URL`. `TORQVOICE_BASE_URL` can still be `http://127.0.0.1:3000`.

### Signature algorithm

Default Twilio signing (account Auth Token, HMAC-SHA1), matching [Twilio's request validation docs](https://www.twilio.com/docs/usage/security#validating-requests) and TorqVoice `src/lib/webhook-signatures.ts`:

1. Take the full URL Twilio was given, including the query string.
2. For `POST` form bodies, sort field names alphabetically and append `name + value` with no delimiters. Values are the decoded form values (`+1555…`, spaces, and so on).
3. HMAC-SHA1 with the Auth Token, Base64-encode, compare to `X-Twilio-Signature`.

The unit test `TestTwilioDocsVector` checks the worked example from those docs (`AuthToken=12345` → `L/OH5YylLD5NRKLltdqwSvS0BnU=`).

Shared-key HMAC-SHA256 (`X-Twilio-Webhooks-Signature-Settings`) is not used. Keep Twilio on Auth Token signing, which is what TorqVoice verifies.

### Ordering

Each queued item gets a conversation key:

- Inbound SMS / MMS / Messenger / WhatsApp: `From` (phone number or `messenger:…` / `whatsapp:…`).
- Outbound status callbacks: `MessageSid`, so `sent` then `delivered` for one message stay in order.
- Voice: `From` when present, otherwise `CallSid`.

Workers never deliver two items for the same conversation at once, and they always pick the oldest pending item in that conversation first. Different conversations run in parallel (`WORKERS`).

Twilio itself does not guarantee status-callback order across the network. The relay preserves the order **it received** events for a conversation.

### Idempotency

Dedup key:

- `MessageSid` / `SmsSid` / `CallSid` + event type + path  
  Event type is `inbound`, `status:<MessageStatus>`, `call:<CallStatus>`, or `recording:<RecordingSid>:<RecordingStatus>`.
- If no SID is present, a SHA-256 of method, path, query, and raw body.

A Twilio retry of the same event is acknowledged with 200 and is not queued again. `sent` and `delivered` for the same `MessageSid` are different events and both forward.

Delivered and purged rows stay until `DEDUP_RETENTION` (default 7 days), then they are deleted. A retry after that window can be delivered again.

### Several relays, DNS failover, Twilio fallback URLs

Each relay has its **own** SQLite file. Dedup is per relay, not cluster-wide.

| Setup | What happens |
| --- | --- |
| One relay | Twilio retries and duplicate POSTs are absorbed. |
| DNS failover / one hostname, one live VPS | Only the live relay sees the request. |
| Primary URL → relay A, fallback URL → relay B | Twilio calls the fallback only when the primary fails (timeout, connection error, or non-2xx). If A already persisted and returned 200, B is not called. If A persisted and then died before answering, Twilio may call B and **both** can later deliver. TorqVoice SMS does not unique-constrain `providerMsgId`, so that can duplicate an inbox row. |
| Active-active, both URLs pointing at two relays | Same duplicate risk. Prefer one active relay plus a fallback that is only used when the primary is down. |

Fallback requests include extra `ErrorCode` and `ErrorUrl` form fields. Those fields are part of the signature and are forwarded as-is.

### Voice limitation

Inbound voice webhooks need TwiML **during the call**. The relay cannot wait for TorqVoice, and TorqVoice has no voice routes today.

For `POST`/`GET` `/api/webhooks/voice/twilio` and `/api/webhooks/voice/twilio/fallback` the relay immediately returns `VOICE_TWIML_FILE` (default: say a prompt, `<Record>`, hang up). Status and recording callbacks get a plain 200. The events are still stored. Live call control (IVR, dial, gather) cannot be proxied through this queue.

Point the Twilio number's voice URL at the relay, and set the recording status callback to `https://relay.example.com/api/webhooks/voice/twilio/recording` if you want those events queued.

## Run on a VPS behind Traefik

The relay does not publish host ports. Traefik, already running on the VPS, terminates TLS and routes `RELAY_HOSTNAME` to the container on the shared Docker network.

Confirm the Traefik network, HTTPS entrypoint, and certificate resolver names:

```bash
docker network ls
docker inspect <traefik-container> --format '{{json .NetworkSettings.Networks}}'
```

Point DNS for the relay hostname at the VPS. Then:

```bash
git clone <this-repo> /opt/torqvoice-twilio-relay
cd /opt/torqvoice-twilio-relay
cp .env.example .env
```

Example `.env` (replace names with the ones from the existing Traefik install):

```bash
PUBLIC_BASE_URL=https://relay.example.com
RELAY_HOSTNAME=relay.example.com
TRAEFIK_NETWORK=traefik
TRAEFIK_ENTRYPOINT=websecure
TRAEFIK_CERTRESOLVER=letsencrypt

TORQVOICE_BASE_URL=http://host.docker.internal:3000
TORQVOICE_PUBLIC_URL=https://torqvoice.example.com
TWILIO_AUTH_TOKEN=replace-me
ADMIN_TOKEN=replace-me-with-a-long-random-string
```

`PUBLIC_BASE_URL` must be the exact HTTPS origin Twilio will call. If Traefik's network is named `proxy`, set `TRAEFIK_NETWORK=proxy`. If the entrypoint is `https` or the resolver is `le`, set those instead of `websecure` / `letsencrypt`.

```bash
docker compose up -d --build
docker compose exec relay wget -qO- http://127.0.0.1:8080/healthz
```

Compose attaches the relay to the external network `${TRAEFIK_NETWORK:-traefik}` and sets these Traefik labels (v2 and v3):

| Label | Value |
| --- | --- |
| `traefik.enable` | `true` |
| `traefik.docker.network` | `${TRAEFIK_NETWORK:-traefik}` |
| `traefik.http.routers.torqvoice-twilio-relay.rule` | `Host(\`${RELAY_HOSTNAME}\`)` |
| `traefik.http.routers.torqvoice-twilio-relay.entrypoints` | `${TRAEFIK_ENTRYPOINT:-websecure}` |
| `traefik.http.routers.torqvoice-twilio-relay.tls` | `true` |
| `traefik.http.routers.torqvoice-twilio-relay.tls.certresolver` | `${TRAEFIK_CERTRESOLVER:-letsencrypt}` |
| `traefik.http.services.torqvoice-twilio-relay.loadbalancer.server.port` | `8080` |

Admin routes stay protected by `ADMIN_TOKEN`. To also restrict `/admin` at Traefik, add an IP allowlist middleware. Traefik v3 uses `ipallowlist`; Traefik v2 uses `ipwhitelist`:

```yaml
# Optional extra labels on the relay service. Give /admin its own router so
# Twilio webhooks stay public.
- traefik.http.middlewares.torqvoice-twilio-relay-admin.ipallowlist.sourcerange=203.0.113.10/32
- traefik.http.routers.torqvoice-twilio-relay-admin.rule=Host(`${RELAY_HOSTNAME}`) && PathPrefix(`/admin`)
- traefik.http.routers.torqvoice-twilio-relay-admin.entrypoints=${TRAEFIK_ENTRYPOINT:-websecure}
- traefik.http.routers.torqvoice-twilio-relay-admin.tls=true
- traefik.http.routers.torqvoice-twilio-relay-admin.tls.certresolver=${TRAEFIK_CERTRESOLVER:-letsencrypt}
- traefik.http.routers.torqvoice-twilio-relay-admin.middlewares=torqvoice-twilio-relay-admin
- traefik.http.routers.torqvoice-twilio-relay-admin.service=torqvoice-twilio-relay
- traefik.http.routers.torqvoice-twilio-relay-admin.priority=100
```

Data lives in the `relay-data` volume (`/data/queue.db`). Back that volume up. Losing it loses undelivered webhooks.

### Point Twilio at the relay

Keep the path and query string TorqVoice already uses. Change only the host to the relay.

**SMS / MMS number** (or Messaging Service inbound URL):

- Primary: `https://relay.example.com/api/webhooks/sms/twilio?org_secret=<TorqVoice webhook secret>`
- Fallback ("Primary handler fails"): the same path on a second relay, or the same relay if you only have one.

**Facebook Messenger sender** (Twilio Console → Channels → Facebook Messenger):

- Callback URL: the same SMS webhook URL as above. TorqVoice files Messenger on `/api/webhooks/sms/twilio`.
- Fallback URL: optional second relay.

**WhatsApp via Twilio**:

- `https://relay.example.com/api/webhooks/whatsapp/twilio/<organizationId>?token=<webhook token>`

**Status callbacks** (optional; TorqVoice does not consume these yet):

- `https://relay.example.com/api/webhooks/sms/twilio/status`

**Voice**:

- Voice URL: `https://relay.example.com/api/webhooks/voice/twilio`
- Fallback: `https://relay.example.com/api/webhooks/voice/twilio/fallback`
- Status callback: `https://relay.example.com/api/webhooks/voice/twilio/status`

`TWILIO_AUTH_TOKEN` on the relay must be the same Auth Token stored on the TorqVoice Twilio connection. After cutover, TorqVoice signature checks succeed because the relay re-signs for `TORQVOICE_PUBLIC_URL`.

If TorqVoice is on the same machine as the relay, a typical pair is:

```
TORQVOICE_BASE_URL=http://127.0.0.1:3000
TORQVOICE_PUBLIC_URL=https://torqvoice.example.com
```

Use `host.docker.internal` or the Docker bridge address when the relay runs in Compose and TorqVoice is on the host. On Linux you can add:

```yaml
extra_hosts:
  - "host.docker.internal:host-gateway"
```

## Config

| Variable | Required | Default | Meaning |
| --- | --- | --- | --- |
| `PUBLIC_BASE_URL` | yes | | HTTPS origin Twilio calls, no trailing slash. Used for signature checks behind Traefik. |
| `RELAY_HOSTNAME` | yes for Traefik | `relay.example.com` | Host() rule Traefik matches |
| `TRAEFIK_NETWORK` | no | `traefik` | Existing external Docker network Traefik uses |
| `TRAEFIK_ENTRYPOINT` | no | `websecure` | Traefik HTTPS entrypoint name |
| `TRAEFIK_CERTRESOLVER` | no | `letsencrypt` | Traefik certificate resolver name |
| `TORQVOICE_BASE_URL` | yes | | Where the relay POSTs |
| `TORQVOICE_PUBLIC_URL` | yes* | `TORQVOICE_BASE_URL` | Origin used when re-signing; must match TorqVoice `NEXT_PUBLIC_APP_URL` |
| `TWILIO_AUTH_TOKEN` | yes | | Twilio Auth Token |
| `ADMIN_TOKEN` | yes | | Bearer token for admin routes |
| `LISTEN_ADDR` | no | `0.0.0.0:8080` | Bind address. Keep IPv4 so Traefik can reach the container. |
| `DATA_DIR` | no | `./data` (`/data` in Docker) | SQLite directory |
| `VOICE_TWIML_FILE` | no | built-in voicemail TwiML | Immediate voice response |
| `FORWARD_TIMEOUT` | no | `15s` | Per-attempt HTTP timeout to TorqVoice |
| `BACKOFF_BASE` | no | `1s` | First backoff cap |
| `BACKOFF_MAX` | no | `5m` | Maximum backoff cap |
| `WORKERS` | no | `4` | Concurrent conversation deliveries |
| `FORWARD_VOICE` | no | `true` | Queue voice events for TorqVoice |
| `FORWARD_STATUS` | no | `true` | Queue SMS status callbacks for TorqVoice |
| `ALERT_WEBHOOK_URL` | no | | POST JSON when an item is older than `ALERT_AFTER` |
| `ALERT_AFTER` | no | `15m` | Age that triggers one alert per item |
| `DEDUP_RETENTION` | no | `168h` | How long delivered/purged keys are kept |
| `MAX_BODY_BYTES` | no | `1048576` | Max webhook body |

\*If unset, it falls back to `TORQVOICE_BASE_URL`. Set it explicitly whenever the POST target is an internal URL.

## Ops

Health: `GET /healthz` (also `/readyz`).

Admin (header `Authorization: Bearer $ADMIN_TOKEN`):

- `GET /admin/stats` — pending, delivering, held, delivered, oldest age, max attempts
- `GET /admin/items?status=pending`
- `POST /admin/items/{id}/retry`
- `POST /admin/items/{id}/purge`

CLI (same token):

The relay is not published on the host. Run the CLI inside the container, or call the public HTTPS URL with the admin token:

```bash
docker compose exec relay relayctl stats
# relayctl list pending
# relayctl retry 12
# relayctl purge 12
```

Logs are JSON on stdout (`docker compose logs -f relay`). Bodies are not logged.

Alert payload example:

```json
{
  "event": "webhook_pending",
  "id": 12,
  "path": "/api/webhooks/sms/twilio",
  "attempts": 8,
  "age_seconds": 960,
  "last_error": "torqvoice HTTP 502"
}
```

## Develop

```bash
go test ./...
PUBLIC_BASE_URL=http://127.0.0.1:8080 \
TORQVOICE_BASE_URL=http://127.0.0.1:3000 \
TORQVOICE_PUBLIC_URL=http://127.0.0.1:3000 \
TWILIO_AUTH_TOKEN=token ADMIN_TOKEN=admin \
DATA_DIR=./data go run ./cmd/relay
```

Tests cover signature validation and re-signing (including Twilio's published vector), queue persistence across reopen, backoff caps, conversation ordering, and an integration run where a fake TorqVoice returns 502 three times and then 200.
