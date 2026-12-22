# Official Codex exec 0.179.0 HTTP reference

Captured on 2026-12-22 from the [Linux x86_64 musl release](https://github.com/openai/codex/releases/tag/rust-v0.179.0). [Provenance](provenance.json) records the source revision, verified release digests, executable hashes, container digest and original zstd payload hashes. The four JSON bodies are the decoded captures with whitespace reformatted. They contain only temporary session identifiers, the CLI's built-in instructions and tools, synthetic inputs and local test output. Header values are allowlisted. No repository, user data or real account credentials were mounted.

## HTTP capture

1. Place the verified `codex` and `codex-code-mode-host` binaries together in an isolated Linux amd64 Alpine 3.24.4 container with a read-only filesystem and a temporary home. Disable external networking, clear proxies and resolve chatgpt.com to 127.0.0.1. Use synthetic login state, the built-in catalog and a local HTTPS listener trusted via `CODEX_CA_CERTIFICATE`.
2. Answer the workspace check locally, reject the WS upgrade with 426, read the complete POST body and respond with SSE `response.completed` including usage. Run `codex exec --skip-git-repo-check -m MODEL -c 'model_reasoning_effort="EFFORT"' 'Say ok'` for each row.
3. Compare the request line, fixed headers, lower-case header order and zstd prefix against [http.json](http.json). Decode each frame before comparing the full request. The streaming window is 2 MiB with no declared content size, dictionary or checksum. Session values and compressed bytes vary.

| File | Model | Effort | Capture |
| --- | --- | --- | --- |
| standard.json | gpt-5.5 | medium | standard1 |
| lite.json | gpt-6.2-sol | low | lite1 |
| astra.json | gpt-6.3-astra | persistent | astra1 |
| compact.json | gpt-5.5 | medium | compact2 |

For Compact V2 set `model_auto_compact_token_limit=100000`. Return a synthetic `response.output_item.done` function call to `update_plan` and a completed event reporting 200000 total tokens. POST 2 contains the call and result followed by a compaction trigger. Return a synthetic compaction item and completion. POST 3 reuses the compaction. The legacy compact endpoint was unused.

The summary, state and cookie probes use gpt-5.5. `summary1` additionally sets `model_reasoning_summary="auto"`. For `state2` and `cookie2`, send a local plan call in the first stream with a synthetic turn state or cookie in the response headers. Only the resulting second POST header order is retained. The response frames and tool calls originate from a local stub.

## Deltas from 0.177.3

- The version and User-Agent changed. All other fixed header values, all four order variants, compression and summary stream options matched the old [HTTP reference](../codex_exec_0177_linux_amd64/http.json).
- All four bodies contain `client_metadata.originator=codex_exec`. The top-level key sets and placement of tools, developer instructions and Compact V2 trigger are unchanged. The Standard and Compact samples add three MCP resource functions. In both Lite samples the description of `functions.exec` changed. Built-in prompts and IDs are sample data. The gateway forwards the caller's tools and content.
- Both Lite samples end in an explicit configuration update matching the top-level effort. Astra carries `disabled` with `context=all_turns` and reports `persistent` in turn metadata. This tail is conditional on model and session state. Do not inject it into unrelated histories. The CLI always supplied tools here. Empty-tool Lite and mixed or divergent efforts use separate synthetic regression cases.

## TLS interoperability

In a separate run, leave the client CA environment unset and mount the ephemeral test CA as the disposable container's trust bundle. Standard, Lite and Astra completed HTTP/1.1 exchanges over TLS 1.3 on the loopback listener. With the original container trust bundle the Standard probe failed with unknown CA alerts before any Responses POST. The Go gateway uses a separate Linux loopback test with an isolated temporary trust root. No TLS implementation or profile changed. ClientHello equality for 0.179.0, external providers and real credentials remain unverified.
