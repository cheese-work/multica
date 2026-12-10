package decisiontx

import (
	"strings"
	"testing"
)

// CHE-12192: two card patterns that stalled CHE-12131. A card that promises a
// passkey card applies a change while no action is attached, and a card that asks
// a human for an Android test device the workspace already owns in a squad.

func TestCheckUnboundPasskeyPromise(test *testing.T) {
	cases := []struct {
		name string
		edit func(first, second map[string]any, ask map[string]any)
		want string // field of the first finding, "" for none
	}{
		{"valid card", func(_, _ map[string]any, _ map[string]any) {}, ""},
		{"incident phrase", func(a, _ map[string]any, _ map[string]any) {
			a["what_happens"] = "Approve now. The passkey card applies the patch."
		}, "ask.options[0].what_happens"},
		{"settings patch applies", func(_, b map[string]any, _ map[string]any) {
			b["what_happens"] = "workspace.settings.patch will apply the new value."
		}, "ask.options[1].what_happens"},
		{"apply via passkey card", func(_, b map[string]any, _ map[string]any) {
			b["pros"] = []string{"We apply the change through the passkey card"}
		}, "ask.options[1].pros"},
		{"decision text", func(_, _ map[string]any, ask map[string]any) {
			ask["decision"] = "Approve so the passkey card applies the setting?"
		}, "ask.decision"},
		{"vietnamese", func(a, _ map[string]any, _ map[string]any) {
			a["what_happens"] = "Thẻ passkey card sẽ áp dụng bản vá."
		}, "ask.options[0].what_happens"},
		{"mention without an apply claim", func(a, _ map[string]any, _ map[string]any) {
			a["what_happens"] = "You approve the card; a separate passkey card follows later."
		}, ""},
		{"settings patch named only", func(a, _ map[string]any, _ map[string]any) {
			a["what_happens"] = "Records that workspace.settings.patch was reviewed."
		}, ""},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			ask := lintAsk(test, tc.edit)
			err := ask.CheckUnboundPasskeyPromise()
			if tc.want == "" {
				if err != nil {
					test.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || err.Field != tc.want || !strings.HasPrefix(err.Problem, "unbound_passkey_promise:") {
				test.Fatalf("err = %v, want unbound_passkey_promise at %s", err, tc.want)
			}
			for _, fix := range []string{"--action-file", "multica decision propose"} {
				if !strings.Contains(err.Problem, fix) {
					test.Errorf("fix message lacks %q: %s", fix, err.Problem)
				}
			}
		})
	}
}

func TestFindAndroidDeviceAsk(test *testing.T) {
	cases := []struct {
		name string
		edit func(first, second map[string]any, ask map[string]any)
		want string
	}{
		{"valid card", func(_, _ map[string]any, _ map[string]any) {}, ""},
		{"incident: provide access to a test phone", func(a, _ map[string]any, ask map[string]any) {
			ask["decision"] = "Provide access to a test phone for the Android proof?"
			a["label"] = "Provide access"
			a["what_happens"] = "Cheese pastes the serial of an Android test phone so the agent can install the build."
		}, "ask.decision"},
		{"asks for an adb serial", func(_, _ map[string]any, ask map[string]any) {
			ask["decision"] = "Send me the ADB serial of a connected phone."
		}, "ask.decision"},
		{"grant adb access", func(_, b map[string]any, _ map[string]any) {
			b["what_happens"] = "You grant adb access to a device on the host."
		}, "ask.options[1].what_happens"},
		{"vietnamese", func(_, _ map[string]any, ask map[string]any) {
			ask["decision"] = "Cung cấp điện thoại Android để chạy thử?"
		}, "ask.decision"},
		{"human-only account question", func(_, _ map[string]any, ask map[string]any) {
			ask["decision"] = "Provide the billing account for the paid plan?"
		}, ""},
		{"android named without asking", func(a, _ map[string]any, _ map[string]any) {
			a["what_happens"] = "The Android build ships to the beta track."
		}, ""},
		{"serial of a license, not a device", func(a, _ map[string]any, _ map[string]any) {
			a["what_happens"] = "Send the license serial number to the vendor."
		}, ""},
	}
	for _, tc := range cases {
		test.Run(tc.name, func(test *testing.T) {
			field, found := lintAsk(test, tc.edit).FindAndroidDeviceAsk()
			if found != (tc.want != "") || field != tc.want {
				test.Fatalf("FindAndroidDeviceAsk = %q, %v; want %q", field, found, tc.want)
			}
		})
	}
}

func TestMatchAndroidDeviceSquad(test *testing.T) {
	squads := []SquadRef{
		{ID: "11111111-1111-1111-1111-111111111111", Name: "web squad", Description: "browser work"},
		{ID: "ce567e90-c230-4cfd-b228-e864f1263ae8", Name: "android device squad", Description: "owns the connected phones"},
	}
	got, ok := MatchAndroidDeviceSquad(squads)
	if !ok || got.ID != squads[1].ID {
		test.Fatalf("match = %+v, %v; want the android device squad", got, ok)
	}
	if _, ok := MatchAndroidDeviceSquad(squads[:1]); ok {
		test.Fatal("a workspace without the squad must not match")
	}
	byDescription := []SquadRef{{ID: "2", Name: "mobile qa", Description: "Android device ownership and ADB lab"}}
	if _, ok := MatchAndroidDeviceSquad(byDescription); !ok {
		test.Fatal("description naming Android device ownership must match")
	}
	if _, ok := MatchAndroidDeviceSquad([]SquadRef{{ID: "3", Name: "android app", Description: "ships the app"}}); ok {
		test.Fatal("an app squad is not a device squad")
	}
}

func TestAndroidDeviceSquadRefusal(test *testing.T) {
	err := AndroidDeviceSquadRefusal("ask.decision", SquadRef{ID: "ce567e90-c230-4cfd-b228-e864f1263ae8", Name: "android device squad"})
	for _, want := range []string{"android_device_squad_bypass:", "android device squad", "ce567e90-c230-4cfd-b228-e864f1263ae8", "--until-issue", "sub-issue"} {
		if !strings.Contains(err.Error(), want) {
			test.Errorf("refusal lacks %q: %s", want, err.Error())
		}
	}
	if err.Field != "ask.decision" {
		test.Errorf("field = %q", err.Field)
	}
}
