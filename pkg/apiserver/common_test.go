package apiserver

import (
	"context"
	"testing"

	xkube "github.com/crossplane-contrib/provider-kubernetes/apis/v1alpha1"
	kconfig "github.com/crossplane-contrib/provider-kubernetes/pkg/kube/config"
	xpv1 "github.com/crossplane/crossplane-runtime/apis/common/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appcatruntime "github.com/vshn/appcat/v4/pkg/comp-functions/runtime"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetKubeClient(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, xkube.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	providerConfig := &xkube.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "injected"},
		Spec: kconfig.ProviderConfigSpec{
			Credentials: kconfig.ProviderCredentials{
				Source: xpv1.CredentialsSourceInjectedIdentity,
			},
		},
	}

	tests := []struct {
		name   string
		labels map[string]string
	}{
		{name: "NoLabel"},
		{name: "LocalLabel", labels: map[string]string{appcatruntime.ProviderConfigLabel: "local"}},
		{name: "InjectedIdentity", labels: map[string]string{appcatruntime.ProviderConfigLabel: "injected"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(providerConfig).Build()
			k := New(c)
			instance := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "instance", Labels: tt.labels}}

			got, err := k.GetKubeClient(context.Background(), instance)
			require.NoError(t, err)
			assert.Equal(t, c, got)
		})
	}
}

func TestGetKubeConfig_NoSecretRef(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	k := New(c)

	_, err := k.getKubeConfig(context.Background(), &xkube.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "broken"},
	})
	require.Error(t, err)
}
