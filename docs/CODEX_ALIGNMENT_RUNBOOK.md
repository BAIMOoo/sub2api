# Codex HTTP alignment operations

The accepted scope is in [the design](CODEX_ALIGNMENT_MONITOR.md). The monitor reports differences and missing evidence. It never fixes the gateway, promotes a baseline, merges code, or deploys an upgrade.

## Installed services

| Unit | Purpose |
| --- | --- |
| `codex-alignment.timer` | Checks the queue every minute; daily due time is 09:00 Asia/Shanghai |
| `codex-alignment.service` | Runs one serial probe matrix, retries pending notifications |
| `codex-alignment-snapshot.timer` | Refreshes a sanitized production receipt every minute |
| `codex-alignment-snapshot.service` | Root-only Docker/DB reads; the runner has neither Docker access nor DB credentials |

The runner lives at `/opt/sub2api-alignment`, configuration at `/etc/sub2api-alignment`, and state at `/var/lib/sub2api-alignment`. All authentication, SMTP, proxy and WeChat values remain in private files. Do not paste those files, native CLI logs, Docker inspections or database rows into issues.

```sh
sudo systemctl list-timers 'codex-alignment*'
sudo systemctl show codex-alignment.service -p ActiveState -p Result -p ExecMainStatus
sudo -u sub2api-alignment /opt/sub2api-alignment/venv/bin/python \
  -m tools.codex_alignment --config /etc/sub2api-alignment/config.json status
```

`latest.json` and `runs/<run>/report.json` contain sanitized results and immutable per-run provenance. `progress.json` records completed phases if the watchdog interrupts a run. `outbox/` retains undelivered notifications separately for each channel. Never treat an old successful result as proof of current health.

Each completed run also writes `latest.md` and `runs/<run>/report.md`: a Chinese report with a plain-language conclusion, request completion counts, scenario results, explained differences, coverage limits, and suggested next steps. It distinguishes successful responses from exact request alignment and exposes incomplete checks even when differences were also found. It includes every difference location already recorded in the JSON report, grouping repeats without truncating the document.

Email includes the entire report in its body and a UTF-8 Markdown attachment. WeChat sends one native `.md` file attachment containing the entire report, with the run ID in its filename; it sends no long text chunks. The file uses iLink’s AES-128-ECB/PKCS#7 media protocol and the WeChat CDN through the same fixed SOCKS exit. Only the exact HTTPS CDN upload endpoint is accepted, and bot authorization stays on the API host. A failed file delivery remains queued; it does not fall back to long text or resend an already delivered email. Legacy partially sent text notices finish by sending the complete document as a file. Delivery is complete only after both channels finish. A process crash after remote acceptance but before saving the local receipt can cause a retry; the message ID remains stable.

The runner command `notify-latest` regenerates and resends the last report, explicitly labeled as an existing result. It makes no model calls and leaves the original JSON and probe schedule unchanged. Run it using the installed service's usual user, working directory, and network restrictions; restore the normal `tick` command afterward. This is useful when improving report wording or checking notification delivery without paying for another live probe.

## What a run does

1. Acquires a process lock and verifies fresh production health, account identity and proxy binding.
2. Reads the exact `main` SHA and its matching Actions conclusion. Missing/failed CI remains separate from production findings.
3. Discovers official stable Codex, verifies published digests for the CLI and its code-mode host, and retains the host's approved binary separately. The 0.179.0 repository target does not authorize changing the host baseline. Switch it only after production upgrade and acceptance under the owner's release gate. Discovery is a drift check, not an update to the [fixed gateway target](CODEX_EXEC_WIRE_CONTRACT.md). The reference contains separate native TLS and synthetic HTTP records, not credential or deployment approval.
4. Captures a separate local default ClientHello offer, then official `codex exec` requests through a local inspection CA and the selected SOCKS exit. Local WebSocket upgrades are rejected so `codex exec` falls back to HTTP. Apps, plugins and analytics are disabled in the synthetic workspace. Desktop, TUI and IDE clients are not covered by this reference.
5. Replays native HTTP payloads through the dedicated loopback gateway key and captures the actual gateway HTTP and ClientHello. Ordinary requests run every day; tools and compaction rotate. Acceptance and official version changes run both. Compaction V2 is observed through `compaction_trigger`, provider compaction output and subsequent replay.
6. Exercises Responses, Chat Completions and Messages independently. These bridge tests check successful completion and converted request semantics, not equality with the `codex exec` workspace prompt.
7. Saves differences, safe input-item context, incomplete checks, versions, hashes, timings and resource measurements. Tool/compaction scenarios without an observed ID-bearing reasoning replay remain `unverified`; sends changed failures, recoveries and daily reminders of persistent inability through QQ SMTP and WeChat.

Install the distribution `bubblewrap` package so official shell tools can keep their read-only sandbox. On Ubuntu 24.04, install `deploy/codex-alignment.apparmor` as `/etc/apparmor.d/codex-alignment` and load it with `apparmor_parser -r`; the systemd unit explicitly selects this profile to permit user namespaces. Host-wide AppArmor settings stay unchanged. The tool probe solves a puzzle to choose the file containing a random sentinel and must return its exact contents. The compact probe first triggers compaction in a disposable Codex home, then resumes the same session with a new puzzle. The probe removes the disposable home when both turns finish.

The initial watchdog is 60 minutes; systemd permits 65 minutes for setup/cleanup. Probes are serial. The CLI request budget is shared across scenarios, and the signed gateway budget counts every observed upstream HTTP attempt, including retries. Neither is a strict money limit. OAuth refresh uses separately bounded encrypted tunnels through the same exit; credentials are never inspected. The systemd network policy denies external addresses except the configured proxy IP.

## Interpreting results

- `pass`: the specific observed check succeeded within its stated scope.
- `drift`: captured comparable fields differ. Paths, not private field values, identify changes.
- `unverified`: missing evidence, unsupported model, unavailable CI, provider rejection, stale snapshot, timeout or resource failure. This is never a pass.

Each report lists boundaries. Native inspected HTTP and the independent default TLS offer are separate measurements; they do not prove same-transaction direct wire equality. Gateway probes use fresh connections. Scoped identity values differ intentionally. The current observer verifies session/body and metadata/header relationships, but opaque turn-metadata JSON contents and the UUID/window-suffix relationship remain unverified. Unknown request fields outside documented exceptions remain in comparisons. Record CI, real supplier acceptance, an installed-database upgrade rehearsal, and the running deployment independently; one result cannot stand in for another.

On 2026-10-18 the selected account's visible model catalog offered Lite models only. The configured live model is `gpt-6-astra`; standard-mode coverage remains offline and is explicitly unavailable live. A newly visible standard model raises a selection-review finding. Do not change the approved baseline to silence a result.

## Triggers and changes

GitHub Actions still waits five minutes on pushes and cancels superseded runs on the same branch/PR; it has no daily count cap. On the production server, idle `tick` checks do not poll GitHub: the monitor coalesces only production image/binary changes and private monitor-rule changes into the latest pending generation after a five-minute quiet window. A live request is never cancelled by a newer trigger. The daily 09:00 Asia/Shanghai run remains a backstop, and every actual run records live repository/CI provenance alongside the production snapshot.

Pushing to `main`, docs-only commits, release tags, CI status transitions, and saving admin account, proxy, group or global application settings do not trigger an extra live run, including representation-only changes such as an empty model mapping becoming absent. The production snapshot still records the complete configuration fingerprint, and every actual run verifies fresh health, account and proxy bindings before sending requests. To check a repository or admin change immediately, use an explicit `acceptance` run; otherwise the next deployment-triggered or scheduled run checks the current configuration. The queue's `generation` identifies trigger inputs, while the report's `production.generation` identifies the complete production configuration.

When updating an existing idle installation to this policy, back up `schedule.json` under the runner lock. If there is no pending/running work and its completed generation matches the current legacy inputs and latest report, rebase only `seen` and `completed` to the new trigger generation, preserving the daily date. Do not reset the daily schedule, discard pending deployment or monitor-config changes, or rewrite historical reports to avoid an upgrade-only probe.

The private runner configuration controls `watchdog_seconds`, `models`, optional native probe settings `model_reasoning_effort` and `model_reasoning_summary`, and request budgets. The private observer configuration also sets gateway attempt limits and allowed probe accounts (`account_id` or an explicit `account_ids` allowlist). If changing the watchdog beyond 60 minutes, review the signed-ticket validity limit and systemd timeout together. Switching between a fixed SOCKS proxy and explicit direct egress (`direct_egress: true` with `proxy_id: null` and empty `proxy_url`) requires updating both the private runner config and the observer config (`direct_egress: true`, `proxy_id: 0`, `proxy_sha256: ""`) together with the systemd egress drop-in. Unmatched or conflicting egress or account changes fail closed.

## Login, notifications and storage

Use the existing local login helper to initiate the official server login. Its credential directory is independent of the production account's refresh state. Do not copy gateway OAuth tokens into it. Re-run the private QQ setup helper when rotating the authorization code. Notification failures stay queued; do not delete the outbox to hide them.

Ordinary evidence expires after 30 days, incident evidence after 90 days, and approved baselines never expire. Interrupted evidence stays for diagnosis. The app-owned observer spool is cleaned by the privileged snapshot helper. At the storage limit the monitor refuses new probes rather than deleting unexpired evidence. Binary cache keeps the approved and current versions and is excluded from the evidence limit; their digests remain in reports.

## Pause and rollback

```sh
sudo systemctl disable --now codex-alignment.timer
```

This prevents new scheduled runs. Let an active probe finish unless it is stuck; stopping its unit kills that isolated probe process group and the next run reports interruption. The snapshot timer is read-only and can also be disabled if retiring the monitor.

The application observer is inactive for ordinary requests. The initial production deployment retains the original application container and a private deployment receipt. The private deployment helper provides an explicit rollback action; review its current phase before running it, require a quiet application and never force-kill live streams. Keep PostgreSQL, Redis, the existing entry route and completed migration proofs intact. The keeper adapter changes only the reviewed application identity; it does not rewrite migration history.

## Offline verification

```sh
python -m pip install -r tools/codex_alignment/requirements.txt
python -m unittest discover -s tools/codex_alignment -p 'test_*.py' -v
cd backend
GOMAXPROCS=2 go test -p 1 -race ./internal/pkg/codexprobe
GOMAXPROCS=2 go test -p 1 -parallel 1 -tags=unit ./internal/pkg/openai ./internal/pkg/tlsfingerprint ./internal/repository \
  ./internal/service ./internal/server/middleware \
  -run 'Codex|Zstd|Compact|OpenAI.*(Retry|Failover|Timeout|401|429|5xx)|HTTPUpstream.*(Disconnect|Timeout)|Alignment' -count=1
```

Fault injection is local/mock only. CI receives no production secrets and makes no live account calls.

## Single authorized Astra check

The approved patrol account may also serve this check. Record the authorized client, model, time window, shared quota and spending limit. Acquire the patrol lock before checking the catalog and hold it through completion. Stop if busy. Keep the official login directory isolated from production gateway tokens and refresh state. Never export, copy or convert login material. Use only the supported login and approved exit.

1. Verify the [Pinned Egress Version](../FORK_CONTRACT.md) and published SHA-256 digests for the target Linux x86_64 CLI and code-mode host. Do not substitute the latest release or the scheduled baseline.
2. Before any model call, require a successful authenticated refresh of the same account's official catalog with `client_version=<target>`. Confirm visible, compatible `gpt-6.3-astra` and Persistent support. Reject cached or bundled fallback lists even if a login record exists or the command succeeds. HTTP 200 alone does not establish availability. Stop on missing evidence. On authentication failure the owner must restore the official login before a fresh check.
3. Proceed only if the selected client can enforce the spending limit and one upstream direct HTTP Responses POST across all attempts. Request Persistent explicitly with a short synthetic prompt. Allow no tool calls, continuation, retries, failover or replay. Stop even on timeout. A prompt alone cannot enforce these limits. Neither a patrol nor the full matrix below fits this budget. Filtering `codexlive` to Responses neither selects Persistent nor caps attempts. It cannot consume an official login directly.
4. Record only sanitized version, model, requested and observed effort, attempt count, usage and outcome. Omit account identifiers, bodies and raw logs. The [0.179.0 Astra sample](../backend/internal/service/testdata/codex_exec_0179_linux_amd64/README.md) shows `persistent` in turn metadata despite `reasoning.effort=disabled`. Require the expected answer and upstream `response.completed` with status `completed`. Completion alone cannot confirm the applied effort. Mark missing evidence `unverified`. Keep official CLI, local candidate SHA, independent native TLS and production deployment results separate.

## Opt-in candidate live verification

Run this full matrix only with explicit authorization for all routes and their request costs.

Use an approved non-production test credential and record the exact candidate SHA. This test makes real, potentially billable supplier requests. It does not start the gateway server, connect to a database, refresh credentials, or change deployment or monitor state. It exercises the public forwarding methods with the real HTTP repository, not ingress authentication or deployment routing.

Use a private JSON file outside the repository, mode `0600`, with `credential_type` (`oauth`, `pat`, or `setup-token`), `access_token`, and `model`. Include `chatgpt_account_id` when the credential requires it; omit it for a bearer-only SetupToken. Include optional `proxy_url` (`http://`, `socks5://`, or `socks5h://` with explicit port) if the approved host must route through a proxy. Run once per available credential type on the approved test host, in series:

```sh
cd backend
SUB2API_CODEX_LIVE_CONFIG=/private/path/live-test.json \
  GOMAXPROCS=2 go test -tags=codexlive -p 1 -parallel 1 \
  ./internal/integration -run '^TestCodexHTTPPinnedLive$' -count=1 -v
```

The test defaults to skipped without the private file and exercises Responses, passthrough, Chat Completions, Messages, compact and two-turn tool continuation. A route completes only with both the expected client response and an observed upstream `response.completed`; a compatibility route's HTTP 200 alone is insufficient. Publish only per-route status and completion, with the requested model, observed wire mode and candidate SHA; never publish credentials, request/response bodies or logs from the private test account. Report each missing credential type as untested live (`unverified`) even if its automated coverage is green.
