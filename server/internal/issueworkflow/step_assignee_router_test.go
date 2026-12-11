package issueworkflow

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

func uid(b byte) pgtype.UUID { return pgtype.UUID{Bytes: [16]byte{b}, Valid: true} }

func TestRouterNotImplementer(t *testing.T) {
	router, engineer, other := uid(1), uid(2), uid(3)
	isRouter := func(id pgtype.UUID) bool { return id == router }
	agent := func(id pgtype.UUID) StepAssignee { return StepAssignee{Type: HandlerAgent, ID: id} }
	cases := []struct {
		name              string
		assignee, handler StepAssignee
		isRouter          func(pgtype.UUID) bool
		want              StepAssignee
	}{
		{"router kept by sticky/kept path becomes the author", agent(router), agent(engineer), isRouter, agent(engineer)},
		{"non-router assignee stays", agent(other), agent(engineer), isRouter, agent(other)},
		{"handler that is itself a router is not used", agent(router), agent(router), isRouter, agent(router)},
		{"no valid handler: nothing to replace with", agent(router), StepAssignee{}, isRouter, agent(router)},
		{"member assignee untouched", StepAssignee{Type: "member", ID: router}, agent(engineer), isRouter, StepAssignee{Type: "member", ID: router}},
		{"no routing configured", agent(router), agent(engineer), nil, agent(router)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RouterNotImplementer(tc.assignee, tc.handler, tc.isRouter); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
