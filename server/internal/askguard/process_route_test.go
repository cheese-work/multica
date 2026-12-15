package askguard

import "testing"

func TestProcessRouteFromSettings(t *testing.T) {
	const leader = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name    string
		raw     string
		want    ProcessRoute
		wantErr bool
	}{
		{"missing key is off", `{}`, ProcessRoute{Mode: ProcessRouteOff}, false},
		{"empty settings is off", ``, ProcessRoute{Mode: ProcessRouteOff}, false},
		{"warn", `{"decision_process_routing":{"mode":"warn","leader_agent_id":"` + leader + `"}}`, ProcessRoute{Mode: ProcessRouteWarn, LeaderAgentID: leader}, false},
		{"route", `{"decision_process_routing":{"mode":"route","leader_agent_id":"` + leader + `"}}`, ProcessRoute{Mode: ProcessRouteRoute, LeaderAgentID: leader}, false},
		{"route without leader is an error that keeps mode route", `{"decision_process_routing":{"mode":"route"}}`, ProcessRoute{Mode: ProcessRouteRoute}, true},
		{"unknown mode is an error", `{"decision_process_routing":{"mode":"block"}}`, ProcessRoute{}, true},
		{"bad leader id is an error that keeps mode route", `{"decision_process_routing":{"mode":"route","leader_agent_id":"nope"}}`, ProcessRoute{Mode: ProcessRouteRoute}, true},
		{"warn with a bad leader id does not claim route", `{"decision_process_routing":{"mode":"warn","leader_agent_id":"nope"}}`, ProcessRoute{}, true},
		{"not an object is an error", `{"decision_process_routing":"route"}`, ProcessRoute{}, true},
		{"off needs no leader", `{"decision_process_routing":{"mode":"off"}}`, ProcessRoute{Mode: ProcessRouteOff}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ProcessRouteFromSettings([]byte(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
