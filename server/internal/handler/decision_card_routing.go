package handler

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/multica-ai/multica/server/internal/decisiontx"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// checkCardRouting runs the CHE-12192 routing guards on a card with no attached
// action. They are not behind decision_card_lint_mode: each refusal names a card
// that cannot work (a passkey promise with nothing bound, a device ask that the
// workspace's device squad owns). It writes the 400 and returns false on refusal.
func (handler *Handler) checkCardRouting(writer http.ResponseWriter, request *http.Request, workspace db.Workspace, ask decisiontx.Ask) bool {
	if err := ask.CheckUnboundPasskeyPromise(); err != nil {
		writeErrorCode(writer, http.StatusBadRequest, decisiontx.CodeUnboundPasskeyPromise, err.Error())
		return false
	}
	field, asksDevice := ask.FindAndroidDeviceAsk()
	if !asksDevice {
		return true
	}
	squad, found, err := handler.androidDeviceSquad(request, workspace)
	if err != nil {
		slog.Error("android device squad lookup failed for decision card", "error", err)
		writeError(writer, http.StatusInternalServerError, "failed to load squads")
		return false
	}
	if !found {
		return true
	}
	refusal := decisiontx.AndroidDeviceSquadRefusal(field, squad)
	writeErrorCode(writer, http.StatusBadRequest, decisiontx.CodeAndroidDeviceSquadBypass, refusal.Error())
	return false
}

// androidDeviceSquad finds the workspace's active squad that owns Android devices, by role.
func (handler *Handler) androidDeviceSquad(request *http.Request, workspace db.Workspace) (decisiontx.SquadRef, bool, error) {
	squads, err := handler.Queries.ListSquads(request.Context(), workspace.ID)
	if err != nil {
		return decisiontx.SquadRef{}, false, fmt.Errorf("list squads: %w", err)
	}
	refs := make([]decisiontx.SquadRef, 0, len(squads))
	for _, squad := range squads {
		refs = append(refs, decisiontx.SquadRef{ID: util.UUIDToString(squad.ID), Name: squad.Name, Description: squad.Description})
	}
	squad, found := decisiontx.MatchAndroidDeviceSquad(refs)
	return squad, found, nil
}
