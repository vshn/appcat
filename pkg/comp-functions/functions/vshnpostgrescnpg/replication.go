package vshnpostgrescnpg

import (
	"fmt"

	vshnv1 "github.com/vshn/appcat/v4/apis/vshn/v1"
	"github.com/vshn/appcat/v4/pkg/comp-functions/functions/common"
	"github.com/vshn/appcat/v4/pkg/comp-functions/runtime"
)

// addReplicationConfig maps replication.mode to the synchronous replication settings of CNPG.
// https://cloudnative-pg.io/docs/current/replication
func addReplicationConfig(svc *runtime.ServiceRuntime, comp *vshnv1.VSHNPostgreSQL, values map[string]any) error {
	mode := comp.Spec.Parameters.Replication.Mode

	var dataDurability string
	switch mode {
	case "sync":
		// Writes continue if no standby is available
		dataDurability = "preferred"
	case "strict-sync":
		// Writes block until a standby is available
		dataDurability = "required"
	default:
		return nil
	}

	// CNPG rejects clusters where the number of synchronous standbys isn't lower than the number of instances
	if instances := comp.GetInstances(); instances < 2 {
		// Don't warn for paused instances
		if instances == 1 {
			svc.AddResult(runtime.NewWarningResult(fmt.Sprintf("replication mode %q needs at least 2 instances, it has no effect", mode)))
		}
		return nil
	}

	return common.SetNestedObjectValue(values, []string{"cluster", "postgresql", "synchronous"}, map[string]any{
		"method":         "any",
		"number":         1,
		"dataDurability": dataDurability,
	})
}
