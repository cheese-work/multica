# A2UI security split spike

This is an isolated experiment, not a production integration. No product route imports it. The only implemented Express forms are `root = DecisionCard("text")` and `root = Chart("title", [1, 2])` inside `<a2ui>` tags. The static arguments use the JSON-literal subset of Express. All other syntax fails closed. The compiler emits a single v1.0 `createSurface` envelope. The local JSON Schema is deliberately narrower than the protocol; it is not a full protocol or Express implementation. It has not been validated against the upstream conformance suite.

Upstream reference: google/A2UI `aaf3b14ece0688a1818bd968cf2991ed85899d8e`, `specification/proposals/express/a2ui_express.md`, `specification/v1_0/docs/a2ui_protocol.md`, and `specification/v1_0/json/agent_to_renderer.json` (Apache 2.0). The prototype does not import upstream code.

```mermaid
flowchart LR
  Agent[Untrusted agent text] --> Compiler[Subset compiler]
  Compiler --> Schema[Strict local catalog schema]
  Schema --> Renderer[Isolated React renderer]
  User[User gesture] --> Renderer
  Renderer --> Host[Host-owned callback]
  Host -. future integration .-> Approval[Existing passkey approval and server]
```

## Boundary and threats

The agent can supply only plain static text and bounded numeric chart data. It cannot choose a function, action target, theme, severity, HTML, JS, data binding, lifecycle command, or arbitrary component. The schema rejects extra keys and mismatched catalogs. React renders text as text. Angle brackets are rejected even in text, so the subset is stricter than React's escaping requires. The host supplies labels and the callback. The current fixture is not an authoritative decision preview and must not be used for a real approval.

The approval policy is `allowedCallers: rendererOnly` and `requiresUserActivation: true`. The agent ingress rejects every function call with `INVALID_FUNCTION_CALL`; there are no agent-callable functions. The renderer invokes the host callback only on a trusted event with active browser user activation. Bindings and passive expressions are unsupported, so they cannot trigger it. These checks are defense in depth, not authorization: a future integration must show the authoritative server-provided decision, target and risk independently of agent text, keep existing role and hold controls, and use `DecisionActionApproval` with its challenge, WebAuthn assertion and payload/preview digests. The server must verify the assertion, target, hold and CAS digest. Never accept an attestation extension merely because an agent supplied it. `action.metadata.extensions` could carry host-generated audit metadata only after verifying origin and binding it to the exact action; it is not implemented here.

The isolated callback does not sign a passkey, perform a hold, verify a digest, send an A2UI action event, or prove server enforcement. It cannot prove a user understood the action. Browser activation and event trust can also vary across browsers and assistive technologies; test the intended clients before any integration. The fixed surface ID is safe only for this one-surface fixture; a real host must allocate unique IDs and own surface lifecycle. The test fixture and host callback are not a production API.

## Catalog choices

- `multica-decision-v1`: exactly one `DecisionCard` root, with bounded static `text`; host-owned approval and labels. The local schema and the `approvalPolicy` in `packages/views/a2ui-spike/wire.ts` define this experiment. The text is explicitly an agent suggestion, never authoritative severity.
- `multica-chart-v1`: exactly one `Chart` root, a bounded static title and 1–50 finite nonnegative numbers up to 1,000,000. The host renders a fixed bar chart using existing `recharts`. A typed catalog is smaller than adopting Vega's full declarative grammar and dependency surface. It intentionally cannot express arbitrary Vega transforms, external data, scripts, URLs or styling. Charts are untrusted claims and must be labelled and reconciled with authoritative data before use.

The schema is enforced again on render, including rejection of `theme`, unknown properties and catalog mismatch. The decision and chart schema fields are static: `$/path` and function expressions do not parse. The upstream protocol supports many more features, including updates, nested components and action metadata; none is claimed here.

## Migration path and limits

1. Keep current `decision-request-card.tsx` and `decision-dm-card.tsx` as the source of authoritative context, role gates, preview and existing approval flow. Introduce an opt-in, visibly attributed suggestion region only after a design review. Never move the trusted approval button or its inputs into agent control.
2. For `issue-runs-cumulative-chart.tsx` and `activity-heatmap.tsx`, define narrow chart variants against real server datasets and preserve accessibility, labels and empty/error states. The sample bar chart does not replace either chart.
3. Before any rollout, use the upstream grammar and catalog conformance suites; add negative tests for nested calls, passive binding, malformed messages, spoofed extensions, stale previews, hold timing, replay and server refusal. Validate a real browser-to-server passkey flow and review browser/assistive-technology behavior. The current test uses a fixture callback and a real Chrome click, not the server.
4. Share a versioned compiler/schema core with doop, sub2api, erus, tevo-studio and tevo-web only after each host defines its own allowlist, authoritative data and action adapters. No action authority or theme travels from the agent between products. This is a possible future direction, not a commitment to migrate those products.
