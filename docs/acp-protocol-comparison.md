# Offline ACP tool protocol comparison

Scope: recovery.6 working tree; synthetic responses only. No production changes or model prompts. Run `go test -count=1 -v -run '^TestProtocol(Replay|CorrectionEvidence)$' .` No tools in the fixtures are executed.

## Reproduction (recovery.6 baseline)

The observed log shape (`invoke_open`, second call, one parsed parameter) is consistent with an omitted `</invoke>`; the exact original response was not recorded. `TestProtocolReplay` sends fake ACP updates through `executeStreamACP` and inspects the emitted stream and close callback. Status is the plugin outcome, not necessarily the outer HTTP status after streaming begins.

| Three-action fixture | ACP prompts | Plugin result | Actions emitted |
|---|---:|---|---:|
| Valid leading batch | 1 | success | 3 |
| Valid after progress | 2 | success after confirmation | 3 |
| Missing second invoke close | 2 | success after repair | 3 |
| Same malformed batch after progress | 1 | 422 | 0 |
| Unknown argument after progress | 1 | 422 | 0 |
| Truncation after progress | 1 | 422 | 0 |
| Explicit example | 1 | literal | 0 |

`confirmMixedACP` requires an ordered reference batch before entering `recoverACPBatch`. When parsing fails there is no reference. The leading path can request a replacement without that reference. The deadline does not resolve this difference. The updated replay tests expect recovery.7 to request confirmation for one missing intermediate close, reject changed actions, and preserve the old behavior when recovery is off.

## Alternatives

- **Native ACP:** [ACP tool calls](https://agentclientprotocol.com/protocol/tool-calls) are reports of agent activity, not arbitrary requests to execute the same action in Zed. Replaying them risks duplicate actions. The local CLI's isolated ACP v1 initialize response did not advertise arbitrary client-function delegation. This was not a production capability probe. `acp.go` sends empty client capabilities and no session MCP servers. [MCP over ACP](https://github.com/agentclientprotocol/agent-client-protocol/blob/main/docs/rfds/mcp-over-acp.mdx) is a separate proposal, not a drop-in solution under the no-MCP constraint.
- **JSON:** Given known frame boundaries, a fixture-specific JSON decoder and the XML decoder both reject the matched malformed cases. This compares decoding, not model generation reliability, streaming boundaries or real token costs. The test policy requests clarification on invalid input; it does not implement a JSON transport.
- **Unified decision model:** Separate detecting a suspect frame, requesting clarification, and accepting a correction. `TestProtocolCorrectionEvidence` tests one narrow oracle: a strictly parsed correction must reproduce the original frame exactly when one structural invoke closing tag is removed. Two positive and eleven negative cases. This is not an authorization check. It intentionally cannot prove intent for missing values, unknown keys, changed formatting, or truncated actions.

## Decision

For recovery.7, use a narrowly scoped comparison reference for a missing sibling boundary and require independent same-session confirmation. Do not convert ACP notifications to tool requests, change wire formats on this evidence, or accept an unverified regenerated batch. The next offline comparison should evaluate complete streamed candidates across chunk splits, cancellation and ambiguous examples, measuring false acceptance separately from recoveries. A real deployment decision also needs a supported integration: [Antigravity terms](https://antigravity.google/terms/) distinguish an ACP UI or subagent from a raw model proxy for an external agent loop.
