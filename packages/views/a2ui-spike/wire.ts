import Ajv from "ajv";

// This deliberately accepts only one static root and no expressions or updates.
const component = {
  oneOf: [
    { type: "object", additionalProperties: false, required: ["id", "component", "text"], properties: {
      id: { const: "root" }, component: { const: "DecisionCard" }, text: { type: "string", maxLength: 500, pattern: "^[^<>]*$" },
    } },
    { type: "object", additionalProperties: false, required: ["id", "component", "title", "values"], properties: {
      id: { const: "root" }, component: { const: "Chart" }, title: { type: "string", maxLength: 200, pattern: "^[^<>]*$" },
      values: { type: "array", minItems: 1, maxItems: 50, items: { type: "number", minimum: 0, maximum: 1000000 } },
    } },
  ],
} as const;
const schema = {
  type: "object", additionalProperties: false, required: ["version", "createSurface"], properties: {
    version: { const: "1.0" }, createSurface: {
      type: "object", additionalProperties: false, required: ["surfaceId", "catalogId", "components"], properties: {
        surfaceId: { const: "spike_surface" }, catalogId: { enum: ["multica-decision-v1", "multica-chart-v1"] },
        components: { type: "array", minItems: 1, maxItems: 1, items: component },
      },
    },
  },
} as const;

type Decision = { id: "root"; component: "DecisionCard"; text: string };
type Chart = { id: "root"; component: "Chart"; title: string; values: number[] };
export type Message = { version: "1.0"; createSurface: { surfaceId: "spike_surface"; catalogId: "multica-decision-v1" | "multica-chart-v1"; components: [Decision | Chart] } };
const check = new Ajv({ strict: true }).compile(schema);

export function validate(input: unknown): Message {
  if (!check(input)) throw new Error("Invalid catalog message");
  const message = input as Message;
  const c = message.createSurface.components[0];
  if ((c.component === "DecisionCard") !== (message.createSurface.catalogId === "multica-decision-v1")) throw new Error("Catalog mismatch");
  return message;
}

export function compile(input: string): Message {
  // Only JSON literals in this subset; expressions, bindings and extra statements fail closed.
  const match = /^\s*<a2ui>\s*root\s*=\s*(DecisionCard|Chart)\(([^\n]*)\)\s*<\/a2ui>\s*$/.exec(input);
  if (!match || input.length > 4096) throw new Error("Unsupported Express");
  let args: unknown;
  try { args = JSON.parse(`[${match[2]}]`); } catch { throw new Error("Invalid static arguments"); }
  if (!Array.isArray(args)) throw new Error("Invalid arguments");
  const isDecision = match[1] === "DecisionCard";
  if (args.length !== (isDecision ? 1 : 2)) throw new Error("Invalid arguments");
  const root = isDecision
    ? { id: "root", component: "DecisionCard", text: args[0] }
    : { id: "root", component: "Chart", title: args[0], values: args[1] };
  return validate({ version: "1.0", createSurface: { surfaceId: "spike_surface", catalogId: isDecision ? "multica-decision-v1" : "multica-chart-v1", components: [root] } });
}

// Host-owned catalog policy. No agent-callable functions are registered.
export const approvalPolicy = { allowedCallers: "rendererOnly", requiresUserActivation: true } as const;
export function createSpikeHost(onApprove: () => void) {
  return {
    onApprove,
    receiveAgentCall(call: { functionCallId: string; callFunction: unknown }) {
      return { version: "1.0", rendererFunctionResponse: { functionCallId: call.functionCallId, error: { code: "INVALID_FUNCTION_CALL", message: "Agent calls are not permitted." } } };
    },
  };
}
