package daemon

import (
	"regexp"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/redact"
)

// toolOutputPreviewBudget keeps the existing byte budget for tool_result
// previews. It does not limit the full output consumed by the agent.
const toolOutputPreviewBudget = 8192

var toolOutputPrivateKeyMarker = regexp.MustCompile(`-----(BEGIN|END) ([A-Z0-9 ]*KEY[A-Z0-9 ]*)-----`)

// toolOutputPreview returns the longest complete-rune prefix within the budget,
// and whether anything was dropped to fit it. Normalize malformed UTF-8 and
// NULs with the existing persistence sanitizer first, so normalization cannot
// expand a byte-bounded preview past the budget.
//
// truncated describes the SOURCE record only: it says the remainder was never
// uploaded and cannot be recovered by scrolling or expanding. Whatever a client
// does to fit the preview on screen is a separate, reversible concern.
func toolOutputPreview(raw string) (preview string, truncated bool) {
	output := redactOpenPrivateKey(redact.Text(raw))
	output = util.SanitizeTextForPostgres(output)
	if len(output) <= toolOutputPreviewBudget {
		return output, false
	}

	end := toolOutputPreviewBudget
	// output is valid UTF-8, so at most three continuation bytes are skipped.
	for !utf8.RuneStart(output[end]) {
		end--
	}
	return output[:end], true
}

func redactOpenPrivateKey(output string) string {
	openAt := -1
	openLabel := ""
	for _, marker := range toolOutputPrivateKeyMarker.FindAllStringSubmatchIndex(output, -1) {
		kind := output[marker[2]:marker[3]]
		label := output[marker[4]:marker[5]]
		switch kind {
		case "BEGIN":
			if openAt >= 0 {
				return output[:openAt] + "[REDACTED PRIVATE KEY]"
			}
			openAt, openLabel = marker[0], label
		case "END":
			if openAt >= 0 && label == openLabel {
				openAt, openLabel = -1, ""
			}
		}
	}
	if openAt >= 0 {
		return output[:openAt] + "[REDACTED PRIVATE KEY]"
	}
	return output
}
