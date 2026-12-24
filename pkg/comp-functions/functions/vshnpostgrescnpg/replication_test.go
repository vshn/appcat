package vshnpostgrescnpg

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/utils/ptr"
)

func Test_replicationMode(t *testing.T) {
	sync := map[string]any{"method": "any", "number": 1, "dataDurability": "preferred"}
	strictSync := map[string]any{"method": "any", "number": 1, "dataDurability": "required"}

	tests := map[string]struct {
		mode      string
		instances int
		expected  any
		warning   bool
	}{
		"unset":                          {mode: "", instances: 3, expected: nil},
		"async":                          {mode: "async", instances: 3, expected: nil},
		"sync with two instances":        {mode: "sync", instances: 2, expected: sync},
		"sync with three instances":      {mode: "sync", instances: 3, expected: sync},
		"strict-sync with two instances": {mode: "strict-sync", instances: 2, expected: strictSync},
		"strict-sync, three instances":   {mode: "strict-sync", instances: 3, expected: strictSync},
		"sync with a single instance":    {mode: "sync", instances: 1, expected: nil, warning: true},
		"strict-sync, single instance":   {mode: "strict-sync", instances: 1, expected: nil, warning: true},
		"strict-sync, paused instance":   {mode: "strict-sync", instances: 0, expected: nil},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			svc, comp := getSvcCompCnpg(t)
			comp.Spec.Parameters.Instances = ptr.To(tc.instances)
			comp.Spec.Parameters.Replication.Mode = tc.mode

			values, err := createCnpgHelmValues(context.TODO(), svc, comp)
			assert.NoError(t, err)

			postgresql := values["cluster"].(map[string]any)["postgresql"].(map[string]any)
			assert.Equal(t, tc.expected, postgresql["synchronous"])

			resp, err := svc.GetResponse()
			assert.NoError(t, err)
			assert.Equal(t, tc.warning, len(resp.GetResults()) == 1)
		})
	}
}
