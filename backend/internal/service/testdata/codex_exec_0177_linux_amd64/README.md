# Official codex exec 0.177.3 Linux x86_64 Layered Reference

Captured on 2026-12-12 in an isolated `linux/amd64` Alpine Linux 3.24.4 container (`--network none`, `--read-only`, `--add-host chatgpt.com:127.0.0.1`, no repository mount, no real credentials or network access) using official SHA256-verified `rust-v0.177.3` binaries (`codex-cli 0.177.3`).

## Verified Binaries (`rust-v0.177.3`, release ID `478976751`)

| Component | Archive SHA256 | Extracted Binary SHA256 |
| --- | --- | --- |
| `codex-x86_64-unknown-linux-musl.tar.gz` | `bd983f2a0525cef736287e86eccc741b51867252eea891ecc2967ad6c83e191a` | `09896056e5ecc23fa753f5bc300cdde6bf0226f5d09aa2fe9f3e7271bfc72d5e` |
| `codex-code-mode-host-x86_64-unknown-linux-musl.tar.gz` | `f3a06d6cbb093796a7bb05e4fd5bf49830f4f4f7c1ad1370bf3d6a19132512ce` | `3ce2ec422fe8b673d2ca02e5248c317429c8366bd85fa7f279c89a6d4612412a` |

## Layer 1: Synthetic OAuth Local Custom-CA HTTP Reference

- Exact observed identity:
  - `version: 0.177.3`
  - `originator: codex_exec`
  - `user-agent: codex_exec/0.177.3 (Alpine Linux 3.24.4; x86_64) unknown (codex_exec; 0.177.3)`
  - `accept-encoding: zstd,gzip` (positioned immediately after `user-agent` and immediately before `cookie` / `host`, confirmed across Standard, Lite, Astra, Compact V2, Cookie, and Turn-State probes)
- New / changed HTTP headers relative to `0.171.0` (fixed lowercase wire order on `POST /backend-api/codex/responses`):
  - `x-codex-exclude-stream-fields: delta.sequence_number,reasoning.added.encrypted_content` (index 1, immediately after `version`)
  - `x-codex-exclude: tools,usage.attribution` (index 2, immediately after `x-codex-exclude-stream-fields`)
  - `x-codex-installation-id: <uuid>` (immediately after `x-codex-routing-hint` and before `x-client-request-id`)
  - `x-codex-turn-state` remains positioned between `x-codex-beta-features` and `x-codex-window-id` (verified via `turn_state_probe`).
  - `x-openai-internal-codex-responses-lite: true` remains positioned between `x-codex-turn-metadata` and `x-codex-routing-hint` on Lite (`gpt-6.2-sol`, `gpt-6.3-astra`).
  - `cookie` remains positioned between `accept-encoding` and `host` (verified via `cookie_probe`).
- Exact zstd request body frame header prefix: `28b52ffd0058` (`content-encoding: zstd`, 2 MiB window `2097152`, no declared decompressed content size, no dictionary `dict_id=0`, no checksum `has_checksum=false`).
- Observed body fixtures and layout changes relative to `0.171.0`:
  - **Standard (`standard.json`, `gpt-5.5`)**: top-level `instructions` remains removed, top-level `tools` retained (`list_agent_models` added; `request_user_input`, `get_goal`, `create_goal`, `update_goal` moved to deferred namespaces `goals` / `message_user`). `client_metadata` omits `mcp_attribution`.
  - **Lite (`lite.json`, `gpt-6.2-sol`)**: leading `input[0]` (`type: additional_tools`) carries `functions` (including `list_agent_models`; `request_user_input` removed from upfront list), `clock`, and `collaboration` namespaces; `input[1..2]` carry `content_item_metadata`; Turn-1 `collaboration_mode.instructions` and trailing `configuration_update` are no longer emitted by default. `parallel_tool_calls: false`, `reasoning: {"effort": "low", "context": "all_turns"}`.
  - **Compact V2 (`compact.json`, `gpt-5.5`)**: mid-turn compaction `POST /backend-api/codex/responses` with `x-codex-beta-features: remote_compaction_v2`, trailing `{"type": "compaction_trigger"}`, and `client_metadata.x-codex-turn-metadata` `compaction` object (`trigger=auto`, `reason=context_limit`, `implementation=responses_compaction_v2`, `phase=mid_turn`, `strategy=memento`).
  - **Astra Persistent (`astra.json`, `gpt-6.3-astra` with `-c 'model_reasoning_effort="persistent"'`)**: supplements `lite.json` with `0.177.3`'s Astra-specific `persistent` wire layout: `reasoning` emits `{"effort": "disabled", "context": "all_turns"}` while `x-codex-turn-metadata` preserves `"reasoning_effort": "persistent"`, `input[2]` adds `persistent_mode.instructions`, `input[6]` adds `persistent_mode.turn_budget`, and `input[8]` adds `current_time.reminder`.
  - **Conditional `stream_options` (captured in `standard_summary` & `astra_summary` with `-c 'model_reasoning_summary="auto"'`)**: `0.177.3` enables `Feature::ConcurrentReasoningSummaries` by default, emitting `"stream_options": {"reasoning_summary_delivery": "sequential_cutoff"}` whenever `reasoning.summary` is non-none (`default_reasoning_summary` in `rust-v0.177.3` `models.json` is `"none"`, so default CLI invocations omit both unless `model_reasoning_summary` is configured).
- **Boundary**: This layer uses a temporary inspection CA (`CODEX_CA_CERTIFICATE` / `SSL_CERT_FILE`) and offline synthetic auth; it is strictly HTTP/header/body/zstd evidence and is **not** native TLS or live provider evidence.

## Layer 2: Independent Native TLS ClientHello Reference

- Captured in separate runs with **no custom CA and no proxy** against a loopback TCP listener on `127.0.0.1:443` recording raw ClientHello records and closing before ServerHello (`gpt-5.5`, `gpt-6.2-sol`, `gpt-6.3-astra`).
- Clean non-tracing run recorded 46 identical ClientHellos per model (`138` total); tracing-tagged cross-check (`RUST_LOG`) confirmed the exact connection breakdown per model (`22` bootstrap/models/accounts_check + `12` `responses_websocket` leg + `12` `responses_http` leg = `46`, separated by `1` explicit fallback log).
- Structural fixture: `backend/internal/pkg/tlsfingerprint/testdata/codex_exec_0177_linux_amd64_clienthello.json`.
- JA3 MD5: `0b85eb0d4981e69064e40753e4f0ac5f` (`alpn: []`, `has_grease: false`) — structurally identical across every field to the `0.171.0` native Linux ClientHello reference and `OpenAICodexLinuxProfile()`.
- **Boundary**: Native ClientHello capture is strictly separate from Layer 1 HTTP capture and terminates before ServerHello. In `0.177.3`, ChatGPT workspace routing discovery (`GET /backend-api/wham/accounts/check`) executes inside both `responses_websocket` and `responses_http` spans prior to `POST /backend-api/codex/responses`; without a trusted CA, TLS closes during discovery handshake, and source inspection of `codex-rs/http-client/src/outbound_proxy.rs` confirms `BackendClient` and `ModelClient` share the same default `native-tls` reqwest connector.
