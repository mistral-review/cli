package directdeploy

import (
	"encoding/json"
	"fmt"

	"github.com/mistral-review/cli/internal/release"
)

// NewDeploymentBlock constructs the root mistral.json "deployment" block
// (organizationId/workspaceId/workflow) exactly as the existing release
// package reads, validates and reinjects it. Today the external Mistral CLI
// writes this block on first deploy; constructing it is the only missing
// piece for a hypothetical direct writer, and it is validated against the
// EXISTING contract (release.ValidateDeploymentBlock) before being returned,
// so no new block shape is invented here.
//
// A missing block must never be guessed: the existing update/resume paths
// refuse to fabricate one, so a resumed deploy without a recorded binding
// fails instead of silently creating a duplicate deployment.
func NewDeploymentBlock(organizationID, workspaceID, workflow string) (json.RawMessage, error) {
	if organizationID == "" || workspaceID == "" || workflow == "" {
		return nil, fmt.Errorf("directdeploy: deployment block requires non-empty organizationId, workspaceId and workflow")
	}
	block, err := json.Marshal(map[string]string{
		"organizationId": organizationID,
		"workspaceId":    workspaceID,
		"workflow":       workflow,
	})
	if err != nil {
		return nil, fmt.Errorf("directdeploy: marshal deployment block: %w", err)
	}
	if err := release.ValidateDeploymentBlock(block); err != nil {
		return nil, fmt.Errorf("directdeploy: constructed block fails the existing release contract: %w", err)
	}
	return block, nil
}
