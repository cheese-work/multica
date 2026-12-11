package handler

import (
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// AgentMayRunOn is the Go side of the shared runtime fence (agent_may_run_on in
// SQL). Legacy branch only: the agent's primary runtime is the runtime.
func AgentMayRunOn(agent db.Agent, runtimeID pgtype.UUID) bool {
	return agent.RuntimeID == runtimeID
}
