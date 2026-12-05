import { createRoot } from "react-dom/client";
import { SpikeSurface } from "./surface";
import { compile, createSpikeHost } from "./wire";

const host = createSpikeHost(() => { document.body.dataset.approved = "yes"; });
document.body.dataset.agentResponse = host.receiveAgentCall({ functionCallId: "1", callFunction: { "@call": "approve" } }).rendererFunctionResponse.error.code;
createRoot(document.getElementById("root")!).render(<SpikeSurface labels={{ suggestion: "Agent suggestion", approve: "Approve" }} message={compile('<a2ui>root = DecisionCard("Proceed?")</a2ui>')} onApprove={host.onApprove} />);
