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
	secret, traffic := ptr("secret"), ptr("traffic")
	list, create := rpcPrefix+listMethod, rpcPrefix+createMethod
	tests := []struct {
		name                      string
		envdToken, trafficToken   *string
		path                      string
		envdHeader, trafficHeader string
		wantErr                   bool
	}{
		{"no tokens", nil, nil, list, "", "", false},
		{"empty envd token is unset", ptr(""), nil, create, "", "", false},
		{"envd token missing", secret, nil, list, "", "", true},
		{"envd token wrong", secret, nil, create, "other", "", true},
		{"envd token right", secret, nil, create, "secret", "", false},
		{"health needs no envd token", secret, nil, healthRoute, "", "", false},
		{"traffic token still required", secret, traffic, list, "secret", "", true},
		{"both tokens right", secret, traffic, list, "secret", "traffic", false},
		{"health keeps the traffic token", secret, traffic, healthRoute, "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest(http.MethodPost, "http://sandbox"+tt.path, nil)
			r.Header.Set(envdAccessTokenHeader, tt.envdHeader)
			r.Header.Set(trafficAccessTokenHeader, tt.trafficHeader)
			sbx := &sandbox.Sandbox{Metadata: &sandbox.Metadata{Config: sandbox.NewConfig(sandbox.Config{
				Envd: sandbox.EnvdMetadata{AccessToken: tt.envdToken},
				Network: &orchestrator.SandboxNetworkConfig{
					Ingress: &orchestrator.SandboxNetworkIngressConfig{TrafficAccessToken: tt.trafficToken},
				},
			})}}
			if err := authorize(r, sbx); tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
