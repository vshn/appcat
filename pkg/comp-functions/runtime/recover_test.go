package runtime

import (
	"context"
	"testing"

	xfnproto "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	vshnv1 "github.com/vshn/appcat/v4/apis/vshn/v1"
)

func TestManager_RunFunction_RecoversFromPanic(t *testing.T) {
	const name = "panicking-test-service"
	called := false
	RegisterService(name, Service[*vshnv1.VSHNRedis]{
		Steps: []Step[*vshnv1.VSHNRedis]{{
			Name: "panic",
			Execute: func(context.Context, *vshnv1.VSHNRedis, *ServiceRuntime) *xfnproto.Result {
				called = true
				panic("boom")
			},
		}},
	})
	t.Cleanup(func() { delete(serviceRegistry, name) })

	xr := `{"apiVersion":"vshn.appcat.vshn.io/v1","kind":"XVSHNRedis","metadata":{"name":"redis"}}`
	req := &xfnproto.RunFunctionRequest{
		Input:    resource.MustStructJSON(`{"apiVersion":"v1","kind":"ConfigMap","data":{"serviceName":"` + name + `"}}`),
		Observed: &xfnproto.State{Composite: &xfnproto.Resource{Resource: resource.MustStructJSON(xr)}},
		Desired:  &xfnproto.State{Composite: &xfnproto.Resource{Resource: resource.MustStructJSON(xr)}},
	}

	resp, err := NewManager(logr.Discard(), false).RunFunction(context.Background(), req)

	assert.True(t, called)
	assert.Nil(t, resp)
	assert.ErrorContains(t, err, "boom")
}
