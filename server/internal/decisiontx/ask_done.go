package decisiontx

// ChoosesDone reports whether picking the option closes the issue as done: it
// carries option_key done, or a typed issue.status.set to done (CHE-9259).
func (option AskOption) ChoosesDone() bool {
	if option.OptionKey == OptionKeyDone {
		return true
	}
	return option.Action != nil && option.Action.Type == ActionStatusSet && option.Action.Params.Status == "done"
}

// ChoosesApproved reports whether picking the option accepts the candidate into
// approved: it carries option_key approved, or a typed issue.status.set to
// approved (CHE-12434).
func (option AskOption) ChoosesApproved() bool {
	if option.OptionKey == OptionKeyApproved {
		return true
	}
	return option.Action != nil && option.Action.Type == ActionStatusSet && option.Action.Params.Status == "approved"
}
