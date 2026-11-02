# Connector reliability and recovery

An MCP internal error does not identify a WhatsApp disconnection. Diagnose the
transport, authentication, application, cache and WhatsApp connection separately.
Event callbacks do not fix a broken connector endpoint or Docker network.

## What this patch changes

- HTTP responses include a server-generated `X-Request-Id`. JSON logs correlate
  it with route category, HTTP status, request time and cancellation.
- MCP tool records include tool name, outcome and duration. They omit arguments,
  message contents, account/chat IDs, callback URLs and credentials. Event
  deliveries log opaque subscription/event IDs, attempt, status and a fixed
  failure category. Raw exceptions and callback response bodies are not logged.
- Panic/error handling returns a readable tool error with the request ID. Cached
  reads have a 15-second context deadline. Authentication has a three-second
  deadline and reports temporary unavailability if that deadline expires.
  There is no blind HTTP/tool retry, especially around sends.
- SQLite busy/locked, full-storage and database errors have clear tool error
  categories. Account status no longer waits for cache metadata while holding
  the account lifecycle lock. That removes a lock amplification path; it was
  identified by inspection, not established as the cause of reported failures.
- `get_account_status` reports connector reachability, WhatsApp socket state,
  cache availability, partial coverage/freshness and send readiness separately.
  It also includes a bounded cache-database probe and connection-wait statistics.
  `last_event_at` and `last_history_sync_at` remain available. A reachable
  database or socket does not establish complete message coverage.
- Cached contact/message/context reads remain available when WhatsApp is offline.
  Media retrieval may still need WhatsApp if the bytes are not already cached.
  Sends still require a connected account and the existing durable operation
  ledger, rate limits and explicit user request.

`/healthz` remains a minimal liveness check. An internally healthy container can
still have broken port publishing, DNS or a failed reverse proxy. Authenticated
`/api/status` and MCP account health provide deeper application information.
Neither can inspect Docker's host networking from inside the container.

## Findings from the current investigation

Read-only checks reproduced an HTTP `502 Bad Gateway` through the existing
cached OAuth MCP bridge. The Docker process was running and its internal
healthcheck passed, but its network attachment list and active port list were
empty. The configured host port binding still existed. Tailscale's proxy pointed
at that missing host listener. Host-side requests to the published service port
failed. This establishes a Docker-to-proxy availability failure for the reproduced
connection attempt, rather than a tool-specific WhatsApp failure.

Container logs also showed refused DNS requests to the host's loopback resolver
while connecting to WhatsApp. The host could resolve the same names. A detached
container network and an unreachable container resolver explain the observed
live-session failures. Other logs reported app-state hash/decryption failures;
they can limit sync coverage, but are not proof of the MCP transport failure.

No panic, SQLite lock error or matching MCP request trace appeared in the
inspected log window. Historical `-32603` calls cannot be assigned a definitive
cause without their original requests/timestamps or the new request diagnostics.
The current `502` is reproduced; resolution of every earlier intermittent error
is not claimed. No production restart, network recreation, credential change,
paid provider call or WhatsApp send was performed for this patch.

## Read-only operator checks

Run on the Docker host. Substitute the actual deployment/service names.
Do not post full `docker inspect`, environment files or unredacted logs publicly.

```sh
docker ps
docker compose ps
docker compose port whatsapp-mcp 8765
docker inspect --format '{{json .NetworkSettings.Networks}}' CONTAINER_NAME
docker inspect --format '{{json .NetworkSettings.Ports}}' CONTAINER_NAME
docker inspect --format '{{json .State.Health.Status}}' CONTAINER_NAME
docker compose exec whatsapp-mcp cat /etc/resolv.conf
tailscale serve status
tailscale funnel status
```

Check liveness inside the container, on its intended published host interface,
and through the configured HTTPS endpoint. An unauthenticated `/mcp` response
of `401` with the expected OAuth challenge shows that HTTP reached the app.
It is not a successful OAuth/tool check. A `502` normally identifies the proxy
path before the tool handler. Compare the request ID in a failed response with
`http_request` and `mcp_tool` records; no app record can also indicate a failure
before the request reaches this process.

Then authenticate through the existing client and call `list_accounts`,
`get_account_status`, `search_contacts` and `list_messages`. Compare cached-read
latency with socket/send availability. Check database contention and disk usage
before considering a WhatsApp re-pair. Re-pairing does not restore a missing
Docker port mapping.

## Proposed production recovery, requires owner approval

The user requested approval before production changes. These steps have not
been run against the live deployment:

1. Record the current image digest, Compose configuration and volume names.
   Take a consistent private backup using [operations guidance](OPERATIONS.md).
   Preserve the existing account/session volume, provider configuration and OAuth
   database. Do not use `down -v` or remove Docker data.
2. From the actual Compose deployment directory, validate configuration:
   `docker compose config --quiet`. Avoid printing expanded secrets.
3. Recreate only the application service to restore network attachment and port
   publishing: `docker compose up -d --no-deps --force-recreate whatsapp-mcp`.
   Use the existing pinned image for networking recovery; do not silently upgrade
   to an unrelated image or alter credentials.
4. Verify its network endpoint, published port and host listener. Compare the
   app's resolver with Docker's intended DNS for that network. If DNS still fails,
   repair the network/daemon resolver configuration according to the host's DNS
   policy. Do not blindly substitute public DNS, which can break tailnet names.
5. Recheck authenticated cached reads through HTTPS, socket reconnect and sync
   freshness. Confirm the paired identity and existing OAuth client access.
   Do not send a test message or retry unknown sends without an explicit test.

After that recovery, separately build and approve deployment of this patch.
A local build can use `make build` or `docker build -t whatsapp-mcp:events-local .`.
For releases after v0.7.0, the standard Dockerfile includes the local history
runtime. Retain the existing history-enabled environment, resource limits and
data volume when moving from an older `-history` tag to a newer standard tag.
Existing v0.7.0 and earlier standard tags do not include that runtime.

Update only the chosen image reference, retaining the same private environment,
volume, network bindings, resource limits and Tailscale/OAuth origin. With approval,
run `docker compose up -d --no-deps whatsapp-mcp`, then verify both MCP discovery
versions, account identity, cached reads and Events. Rescan the ChatGPT plugin
before testing a single explicit event subscription. This source change has not
been published as a release or container image.

## Uncertain sends

A timeout can happen after WhatsApp accepted a message. Keep the original
`idempotency_key` and call `get_send_status`. An `unknown` operation must not be
resent with a new key. The patch leaves send dispatch, operation recovery and
provider spending behavior intact. Event retries only repeat signed metadata
callbacks, never the WhatsApp send or paid transcription.
