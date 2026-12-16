package handler

import "strings"

// composeProposalAsk is the ask text of a proposal. The server writes it from
// the action's template; the agent's reason appears only as a labelled quote.
// The change and the raw parameters are not repeated here (CHE-13224): the card
// shows the change from the stored preview, and keeps the raw values and the
// action slug behind its technical details, so the ask stays a short plain-language lead.
func composeProposalAsk(issueID string, draft *decisionActionDraft, reason string) string {
	ask := "**Proposed action**\n"
	if template := draft.Definition.Template; template.Title != "" {
		ask += "**" + template.Title + "**\n" + template.Summary + "\n"
	}
	ask += "Issue: [Issue](mention://issue/" + issueID + ")"
	if reason = strings.TrimSpace(reason); reason != "" {
		ask += "\n\n**Agent's note (not verified)**\n> " + strings.ReplaceAll(strings.ReplaceAll(reason, "\r", ""), "\n", "\n> ")
	}
	return ask
}
