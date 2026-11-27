//go:build linux

package checkpoint

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
)

func TestAuthorizeRequiresTheEnvdAccessToken(t *testing.T) {
	t.Parallel()

	ptr := func(s string) *string { return &s }
	newSandbox := func(envdToken, trafficToken *string) *sandbox.Sandbox {
		return &sandbox.Sandbox{
			Metadata: &sandbox.Metadata{
				Config: sandbox.NewConfig(sandbox.Config{
					Envd: sandbox.EnvdMetadata{AccessToken: envdToken},
					Network: &orchestrator.SandboxNetworkConfig{
						Ingress: &orchestrator.SandboxNetworkIngressConfig{TrafficAccessToken: trafficToken},
					},
				}),
			},
		}
	}

	listPath := rpcPrefix + listMethod
	createPath := rpcPrefix + createMethod

	tests := []struct {
		name         string
		envdToken    *string
		trafficToken *string
		path         string
		headers      map[string]string
		wantErr      bool
	}{
		{name: "no tokens", path: listPath},
		{name: "empty envd token is unset", envdToken: ptr(""), path: createPath},
		{name: "envd token missing", envdToken: ptr("secret"), path: listPath, wantErr: true},
		{name: "envd token wrong", envdToken: ptr("secret"), path: createPath, headers: map[string]string{envdAccessTokenHeader: "other"}, wantErr: true},
		{name: "envd token right", envdToken: ptr("secret"), path: createPath, headers: map[string]string{envdAccessTokenHeader: "secret"}},
		{name: "health needs no envd token", envdToken: ptr("secret"), path: healthRoute},
		{
			name: "traffic token still required", envdToken: ptr("secret"), trafficToken: ptr("traffic"), path: listPath,
			headers: map[string]string{envdAccessTokenHeader: "secret"}, wantErr: true,
		},
		{
			name: "both tokens right", envdToken: ptr("secret"), trafficToken: ptr("traffic"), path: listPath,
			headers: map[string]string{envdAccessTokenHeader: "secret", trafficAccessTokenHeader: "traffic"},
		},
		{name: "health keeps the traffic token", envdToken: ptr("secret"), trafficToken: ptr("traffic"), path: healthRoute, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := httptest.NewRequest(http.MethodPost, "http://sandbox"+tt.path, nil)
			for k, v := range tt.headers {
				r.Header.Set(k, v)
			}

			err := authorizeWithEnvd(r, newSandbox(tt.envdToken, tt.trafficToken))
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
