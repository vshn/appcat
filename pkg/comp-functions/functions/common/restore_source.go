package common

import (
	_ "embed"

	"github.com/vshn/appcat/v4/pkg/comp-functions/runtime"
	batchv1 "k8s.io/api/batch/v1"
)

//go:embed restore_source.sh
var restoreSourceHelpers string

// RestoreScript prepends the helpers that verify the ownership of the restore source to the given script.
func RestoreScript(script string) string {
	return restoreSourceHelpers + script
}

// KeepObservedJobArgs sets the container args of the job to those of the already existing job, if there is one.
// Jobs are immutable, so changing the script of an existing job would break the sync of its kube object.
// Restore jobs also must never run twice, so replacing the job is not an option.
func KeepObservedJobArgs(svc *runtime.ServiceRuntime, job *batchv1.Job, resourceName string) {
	observed := &batchv1.Job{}
	if err := svc.GetObservedKubeObject(observed, resourceName); err != nil {
		return
	}

	containers := job.Spec.Template.Spec.Containers
	for i, c := range observed.Spec.Template.Spec.Containers {
		if i < len(containers) && containers[i].Name == c.Name {
			containers[i].Args = c.Args
		}
	}
}
