package workflowfailover

import "testing"

func TestParseRejectsIdenticalRawDuplicatePrimaryKey(t *testing.T) {
	a, b, r := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	alt := `[{"agent_id":"` + b + `","runtime_id":"` + r + `"}]`
	raw := `{"enabled":true,"routes":{"` + a + `":` + alt + `,"` + a + `":` + alt + `}}`
	if _, err := Parse([]byte(raw)); err == nil {
		t.Fatal("identical raw duplicate primary key accepted")
	}
}
