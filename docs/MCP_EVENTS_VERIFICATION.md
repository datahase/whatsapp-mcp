# MCP Events verification

Checked 2 November 2026 against the local unreleased source. No production
upgrade, source publication, container publication, live subscription approval,
paid transcription/generation, bulk history request or WhatsApp send was run.

## Completed checks

| Check | Actual result |
| --- | --- |
| `go test -race ./...` | Passed, including account, AI, OAuth, client, history, HTTP, MCP, Events, media, rate-limit, security and store packages. AI/provider tests use mocks. |
| Final affected-package race checks | Passed for store, client, Events, MCP, HTTP, account and OAuth packages. History race tests also passed after the source-origin change. |
| `go test -tags=e2e -count=1 ./e2e/...` | Passed with the real locally built binary and synthetic unpaired accounts, 66.493 seconds in the final run. These are MCP/application tests, not real WhatsApp/ChatGPT acceptance. |
| `go vet ./...` and `go vet -tags=e2e ./e2e/...` | Passed. |
| Staticcheck v0.8.2 | Passed after replacing a numeric HTTP status with the standard constant. |
| Formatting, `git diff --check`, smoke-script shell syntax | Passed. |
| Repeated history ordering fixture | Five race-enabled runs passed after isolating its synthetic ordering rows from a queued background job left by earlier test requests. Production job ordering was unchanged. |

Synthetic Events coverage includes transactional source/journal rollback,
history inserts and merges, duplicate socket messages, outbound-loop suppression,
edits/revokes, completed-transcript reuse, commit wakeups, durable delivery retry
and restart recovery, subscription identity, expired/rotated keys, revoked OAuth
access, failed callbacks, `410`/`413`, exhausted attempts, filtered account/chat
isolation, foreign-owner acknowledgments, safe replay, ordered retries, invalid
challenge/signature rejection, public-address checks, resolved loopback rejection,
redirect blocking and both legacy/modern capability discovery. Existing uncertain
send/restart tests remained enabled and passed.

## Live read-only findings

The existing cached OAuth bridge failed with HTTP `502 Bad Gateway`. Docker
reported a running, internally healthy application, but no network attachments
or active published ports, despite a configured port binding. Host requests to
the intended listener failed, while the Tailscale proxy still targeted it.
Container logs showed refused DNS queries to a loopback resolver; host DNS worked.
This is evidence of the current Docker/proxy/DNS failure, not proof of the cause
of every earlier `-32603`. The old service has no request traces to settle those
historical failures. No live networking or account state was changed.

## Blocked or unverified

- Local Docker build failed because the Docker VM had insufficient free space
  for runtime packages (`/var/cache/apt/archives`). An earlier FFmpeg TLS download
  error recovered and the source checksum passed before the disk failure. No
  Docker cleanup was performed. No finished image or container-smoke result is
  claimed. The smoke script now checks 18 core tools and four event definitions.
- A real ChatGPT callback subscription, event-triggered review, batching behavior,
  and receipt/review correlation are unverified. They require deployment approval
  and a single explicit owner test in a Work/Cloud-capable ChatGPT session.
- Native deployed ARM64/AMD64 container validation and proxy recovery remain
  separate acceptance checks. Existing live v0.6.3 images do not contain this patch.
- There is no event history before the journal is installed. WhatsApp sync remains
  incomplete. Time-bounded replay (`maxAgeMs`) is explicitly unsupported; use a
  saved safe cursor. Event storage is retained without automatic pruning.
- Callback signing secrets use the existing private volume/file-permission model,
  not a new external secret service. Protect backups accordingly.

Follow [Events setup](MCP_EVENTS.md) for client setup and
[connector diagnostics](CONNECTOR_DIAGNOSTICS.md) for the concrete recovery and
subsequent deployment steps. A healthy liveness response or accepted webhook must
not be reported as a successful end-to-end ChatGPT workflow.
