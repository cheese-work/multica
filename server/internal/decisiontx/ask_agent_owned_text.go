package decisiontx

// CHE-12607 (council CHE-12599): one agent-owned check for free text that
// reaches a person without a typed card: an agent comment that mentions a
// member, and the stored text of a refused ask that ask recovery would send.
// Cards run the same step patterns in ask.go, ask_steps.go and
// ask_agent_owned_question.go.
//
// Free text is read more narrowly than a card. A merge clause is not checked
// ("ready to merge" is a status report, and a comment has no field that says
// the target), and a text that names an escalation class stays askable.

// AgentOwnedAsk reports whether text hands a person an agent-owned step, and if
// so the refusal: the general rule plus the exact `multica git ...` command
// when the step has one. A draft PR push, update or open is refused unless the
// text also names a merge, a release, a new repository, production, secrets,
// spend or an irreversible action (Q1). Any other agent-owned step is refused
// unless the text names one of the five escalation classes.
func AgentOwnedAsk(text string) (problem string, refused bool) {
	text = notIrreversible.ReplaceAllString(text, " ")
	if hardEscalation.MatchString(text) {
		return "", false
	}
	if questionDraftStep.MatchString(text) {
		return agentOwnedProblem(text), true
	}
	if escalationClass.MatchString(text) || !agentOwnedStep.MatchString(text) {
		return "", false
	}
	return agentOwnedProblem(text), true
}
