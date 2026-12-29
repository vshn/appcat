package vshnredis

// test cases for the function RestoreBackup

import (
	"context"
	"strings"

	"testing"

	xkube "github.com/vshn/appcat/v4/apis/kubernetes/v1alpha2"
	vshnv1 "github.com/vshn/appcat/v4/apis/vshn/v1"
	"github.com/vshn/appcat/v4/pkg/comp-functions/functions/commontest"
	"github.com/vshn/appcat/v4/pkg/comp-functions/runtime"
	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/yaml"

	"github.com/stretchr/testify/assert"
)

func TestRestoreBackup_NoConfig(t *testing.T) {
	ctx := context.Background()
	expectResult := runtime.NewWarningResult("Composite is missing backupName or claimName namespace, skipping transformation")

	t.Run("WhenNoRestore_ThenNoErrorAndNoChanges", func(t *testing.T) {

		// Given
		io := commontest.LoadRuntimeFromFile(t, "vshnredis/restore/01-GivenNoRestoreConfig.yaml")

		// When
		result := RestoreBackup(ctx, &vshnv1.VSHNRedis{}, io)

		// Then
		assert.Equal(t, expectResult, result)
	})
}

func TestRestoreBackup_IncompleteConfig(t *testing.T) {
	ctx := context.Background()

	expectResultCN := runtime.NewWarningResult("Composite is missing backupName or claimName namespace, skipping transformation")

	t.Run("WhenNoRestore_ThenNoErrorAndNoChanges", func(t *testing.T) {

		// Given
		io := commontest.LoadRuntimeFromFile(t, "vshnredis/restore/01-GivenRestoreConfigNoCN.yaml")
		// When
		resultCN := RestoreBackup(ctx, &vshnv1.VSHNRedis{}, io)

		// Then
		assert.Equal(t, expectResultCN, resultCN)

		// Given
		io = commontest.LoadRuntimeFromFile(t, "vshnredis/restore/01-GivenRestoreConfigNoBN.yaml")

		// When
		resultBN := RestoreBackup(ctx, &vshnv1.VSHNRedis{}, io)

		// Then
		assert.Equal(t, expectResultCN, resultBN)
	})
}

func TestRestoreBackup(t *testing.T) {
	ctx := context.Background()

	// return Normal and new job resources in Desired
	io := commontest.LoadRuntimeFromFile(t, "vshnredis/restore/01-GivenRestoreConfig.yaml")

	result := RestoreBackup(ctx, &vshnv1.VSHNRedis{}, io)
	assert.Nil(t, result)

	resNamePrepJob := "redis-gc9x4-bar-prepare-job"
	kubeObjectPrepJob := &xkube.Object{}
	assert.NoError(t, io.GetDesiredComposedResourceByName(kubeObjectPrepJob, resNamePrepJob))

	j := &batchv1.Job{}

	assert.NoError(t, yaml.Unmarshal(kubeObjectPrepJob.Spec.ForProvider.Manifest.Raw, j))
	assert.Equal(t, resNamePrepJob, j.ObjectMeta.Name)
	assert.Contains(t, j.Spec.Template.Spec.Containers[0].Args[0], "resolve_source_composite()")
}

func TestRestoreBackup_ExistingJobKeepsScript(t *testing.T) {
	svc := commontest.LoadRuntimeFromFile(t, "vshnredis/restore/02-GivenExistingPrepareJob.yaml")

	assert.Nil(t, RestoreBackup(context.Background(), &vshnv1.VSHNRedis{}, svc))

	j := &batchv1.Job{}
	assert.NoError(t, svc.GetDesiredKubeObject(j, "redis-gc9x4-bar-prepare-job"))
	assert.Equal(t, []string{"old script"}, j.Spec.Template.Spec.Containers[0].Args)
}

func Test_truncateObjectName(t *testing.T) {
	// Existing jobs must keep their name, otherwise the instance would be restored again
	assert.Equal(t, "redis-gc9x4-bar.baz-restore-job", truncateObjectName("redis-gc9x4-bar.baz-restore-job"))
	assert.Equal(t, strings.Repeat("a", 63), truncateObjectName(strings.Repeat("a", 63)))

	prefix := "redis-gc9x4-" + strings.Repeat("b", 60)
	prepare, restore := truncateObjectName(prefix+"-prepare-job"), truncateObjectName(prefix+"-restore-job")
	assert.LessOrEqual(t, len(prepare), 63)
	assert.LessOrEqual(t, len(restore), 63)
	assert.NotEqual(t, prepare, restore)
}
