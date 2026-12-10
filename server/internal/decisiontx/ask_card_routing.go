package decisiontx

import (
	"fmt"
	"regexp"
	"strings"
)

// CHE-12192: two card patterns stalled CHE-12131 on 10 Dec 2026, and both are
// refused at send time.
//
//   - unbound_passkey_promise: the card says a passkey card (or
//     workspace.settings.patch) applies a change, but no action is attached, so
//     nothing applies after the human approves.
//   - android_device_squad_bypass: the card asks a human for an Android test
//     device (serial, ADB, phone access) while the workspace has a squad that owns
//     the connected devices.
//
// Both rules read the visible card text only. They name no host, model or agent;
// the squad is found by role (name or description), never by id.

const (
	CodeUnboundPasskeyPromise    = "unbound_passkey_promise"
	CodeAndroidDeviceSquadBypass = "android_device_squad_bypass"
)

var (
	// A passkey card or settings patch, and an apply verb after it in the same sentence.
	passkeyAppliesAfter = regexp.MustCompile(`(?i)(?:passkey (?:card|action)|workspace\.settings\.patch)[^.\n!?]{0,60}(?:\bapplies\b|\bwill apply\b|\bis applied\b|\bapplied\b|áp dụng)`)
	// An apply verb, then "via / through / by / using" the passkey card.
	passkeyAppliesVia = regexp.MustCompile(`(?i)\bapply(?:ing)?\b[^.\n!?]{0,60}\b(?:via|through|by|with|using)\b[^.\n!?]{0,20}(?:passkey (?:card|action)|workspace\.settings\.patch)`)

	// An ask verb and a device term in one sentence: a human is asked to supply a device.
	askVerb    = regexp.MustCompile(`(?i)\b(?:provide|provides|give|gives|share|shares|paste|pastes|send|sends|supply|supplies|grant|grants|hand over|plug in|connect|tell|enter)\b|cung cấp|cấp quyền|gửi|đưa|chia sẻ|dán`)
	deviceTerm = regexp.MustCompile(`(?i)\bandroid\b|\badb\b|\b(?:test|physical|real|usb) (?:phone|device)s?\b|\b(?:a|the|your) phone\b|\bdevice serial\b|\bphone serial\b|điện thoại`)
	sentence   = regexp.MustCompile(`[.\n;!?]+`)

	// A squad that owns Android devices: "android" and "device" together in its name or description.
	androidDeviceSquad = regexp.MustCompile(`(?i)\bandroid\b.{0,40}\bdevices?\b|\bdevices?\b.{0,40}\bandroid\b`)
)

// cardText is one visible text of a card with the field path a refusal names.
type cardText struct{ field, text string }

// visibleTexts lists the human-visible fields of a card, in render order. The
// context is read only when withContext is set.
func (ask Ask) visibleTexts(withContext bool) []cardText {
	var texts []cardText
	add := func(field, text string) {
		if strings.TrimSpace(text) != "" {
			texts = append(texts, cardText{field, text})
		}
	}
	if withContext {
		add("ask.context_eli10", ask.ContextELI10)
	}
	add("ask.decision", ask.Decision)
	add("ask.recommendation", ask.Recommendation)
	add("ask.why_human", ask.WhyHuman)
	for index, step := range ask.Steps {
		add(fmt.Sprintf("ask.steps[%d]", index), step)
	}
	for index, step := range ask.HumanSteps {
		add(fmt.Sprintf("ask.human_steps[%d].action", index), step.Action)
	}
	for index, option := range ask.Options {
		prefix := fmt.Sprintf("ask.options[%d]", index)
		add(prefix+".label", option.Label)
		add(prefix+".what_happens", option.WhatHappens)
		for _, pro := range option.Pros {
			add(prefix+".pros", pro)
		}
		for _, con := range option.Cons {
			add(prefix+".cons", con)
		}
	}
	return texts
}

// CheckUnboundPasskeyPromise refuses a card whose text says a passkey card or
// workspace.settings.patch applies a change. The caller runs it only on a card
// with no attached action, so no passkey card is bound to what the text promises.
func (ask Ask) CheckUnboundPasskeyPromise() *AskError {
	for _, item := range ask.visibleTexts(true) {
		if passkeyAppliesAfter.MatchString(item.text) || passkeyAppliesVia.MatchString(item.text) {
			return &AskError{item.field, CodeUnboundPasskeyPromise + ": the text says a passkey card or workspace.settings.patch applies a change, but this card has no action attached, so nothing applies after approval; attach the action with --action-file, or use multica decision propose, and read back requires_passkey: true"}
		}
	}
	return nil
}

// FindAndroidDeviceAsk returns the field of the first text that asks a human to
// provide an Android test device (serial, ADB or phone access).
func (ask Ask) FindAndroidDeviceAsk() (field string, found bool) {
	for _, item := range ask.visibleTexts(false) {
		for _, part := range sentence.Split(item.text, -1) {
			if askVerb.MatchString(part) && deviceTerm.MatchString(part) {
				return item.field, true
			}
		}
	}
	return "", false
}

// SquadRef is the part of a squad the device rule reads.
type SquadRef struct{ ID, Name, Description string }

// MatchAndroidDeviceSquad finds the squad that owns Android devices by role: its
// name or description names Android devices. It never matches an id.
func MatchAndroidDeviceSquad(squads []SquadRef) (SquadRef, bool) {
	for _, squad := range squads {
		if androidDeviceSquad.MatchString(squad.Name) || androidDeviceSquad.MatchString(squad.Description) {
			return squad, true
		}
	}
	return SquadRef{}, false
}

// AndroidDeviceSquadRefusal is the refusal for a card that asks a human for an Android device.
func AndroidDeviceSquadRefusal(field string, squad SquadRef) *AskError {
	return &AskError{field, fmt.Sprintf("%s: this workspace has an Android device squad (%q, %s) that owns the connected devices; do not ask a human for a device, serial or ADB access; create a test sub-issue assigned to that squad and wait on it with an --until-issue wakeup", CodeAndroidDeviceSquadBypass, squad.Name, squad.ID)}
}
