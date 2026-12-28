package serve

import "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"

// buildIsolatedPersonaPrompt is the prompt of a reviewer that shares it with
// nobody, without the checks section.
func buildIsolatedPersonaPrompt(persona PRReviewPersona, rubric prResolvedRubric, params PRReviewParams, scope prDiffScope, gate prgate.Report, pctx prContextView, intent string) string {
	return prPersonaLine(persona) + buildPRReviewChange(rubric, params, scope, gate, pctx, intent)
}
