package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/e2b/e2b-webhook/provider"
)

func withAppendix(extra map[string]string) map[string]string {
	anns := map[string]string{
		annCubeImage:                  "registry.example/cube:latest",
		annCubeArgs:                   `["/bin/sleep","3600"]`,
		"cube.master.rootfs.image_id": "rfs-test",
	}
	for k, v := range extra {
		anns[k] = v
	}
	return anns
}

func TestCubeProviderUsesExistingAnnotations(t *testing.T) {
	result, err := NewCubeProvider("").Resolve(context.Background(), provider.Request{
		Annotations: withAppendix(map[string]string{
			"cube.dev/template-id": "tpl-base",
			"cube.dev/vcpu":        "2",
			"cube.dev/ram-mb":      "2048",
			"cube.dev/disk-mb":     "1G",
		}),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.RuntimeClass != "cube" || result.Annotations["cube.dev/template-id"] != "tpl-base" {
		t.Fatalf("result = %+v", result)
	}
	if result.Annotations["cube.dev/vcpu"] != "2" || result.Annotations["cube.dev/ram-mb"] != "2048" {
		t.Fatalf("annotations = %v", result.Annotations)
	}
	if result.Annotations["cube.dev/disk-mb"] != "1G" {
		t.Fatalf("disk = %v", result.Annotations)
	}
	if result.Annotations[provider.AnnBackend] != "cube" || result.Annotations[provider.AnnTemplate] != "tpl-base" {
		t.Fatalf("unified annotations missing: %v", result.Annotations)
	}
}

func TestCubeProviderResolvesTemplateAndDisk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/templates/resolve":
			_, _ = w.Write([]byte(`{"template_id":"tpl-ready","vcpu":4,"ram_mb":8192}`))
		case r.Method == http.MethodGet && r.URL.Path == "/templates/tpl-ready":
			_, _ = w.Write([]byte(`{
				"templateID":"tpl-ready",
				"createRequest":{
					"annotations":{"cube.master.rootfs.writable_layer_size":"1536Mi"},
					"volumes":[{"name":"cube_rootfs_rw","volume_source":{"empty_dir":{"size_limit":"1536Mi"}}}]
				}
			}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := NewCubeProvider(srv.URL).Resolve(context.Background(), provider.Request{
		Template:    "ready",
		Annotations: withAppendix(nil),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.Annotations["cube.dev/template-id"] != "tpl-ready" || result.Annotations["cube.dev/vcpu"] != "4" || result.Annotations["cube.dev/ram-mb"] != "8192" {
		t.Fatalf("annotations = %v", result.Annotations)
	}
	if result.Annotations["cube.dev/disk-mb"] != "1536Mi" {
		t.Fatalf("disk-mb = %v", result.Annotations)
	}
	if result.Annotations[provider.AnnBackend] != "cube" {
		t.Fatalf("missing sandbox.cri/backend: %v", result.Annotations)
	}
}

func TestCubeProviderKeepsPrivateTemplateIDOnValidate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/templates/resolve":
			_, _ = w.Write([]byte(`{"template_id":"tpl-resolved","vcpu":2,"ram_mb":2048}`))
		case r.Method == http.MethodGet && r.URL.Path == "/templates/tpl-base":
			_, _ = w.Write([]byte(`{"createRequest":{"annotations":{"cube.master.rootfs.writable_layer_size":"1G"}}}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := NewCubeProvider(srv.URL).Resolve(context.Background(), provider.Request{
		// req.Template matches the private key so validation still hits resolve
		// without treating the sources as a conflict.
		Template: "tpl-base",
		Annotations: withAppendix(map[string]string{
			"cube.dev/template-id": "tpl-base",
			"cube.dev/vcpu":        "2",
			"cube.dev/ram-mb":      "2048",
			"cube.dev/disk-mb":     "1G",
		}),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.Annotations[annCubeTemplate] != "tpl-base" {
		t.Fatalf("private template-id overwritten: %v", result.Annotations)
	}
}

func TestCubeProviderRejectsConflictingTemplateSources(t *testing.T) {
	_, err := NewCubeProvider("").Resolve(context.Background(), provider.Request{
		Template: "other",
		Annotations: withAppendix(map[string]string{
			"cube.dev/template-id": "tpl-base",
			"cube.dev/vcpu":        "2",
			"cube.dev/ram-mb":      "2048",
			"cube.dev/disk-mb":     "1G",
		}),
	})
	if err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("want conflict error, got %v", err)
	}
}

func TestCubeProviderSkipsQuantityCheckWithoutAPIURL(t *testing.T) {
	// Without CUBE_API_URL the provider cannot compare against the template.
	// Full private specs are accepted; quantity equality is only enforced when
	// the API is configured (see TestCubeProviderRejectsRamMismatch).
	result, err := NewCubeProvider("").Resolve(context.Background(), provider.Request{
		Annotations: withAppendix(map[string]string{
			"cube.dev/template-id": "tpl-base",
			"cube.dev/vcpu":        "2",
			"cube.dev/ram-mb":      "512",
			"cube.dev/disk-mb":     "1G",
		}),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.Annotations[annCubeRAM] != "512" {
		t.Fatalf("annotations = %v", result.Annotations)
	}
}

func TestCubeProviderRejectsIncompleteAppendix(t *testing.T) {
	_, err := NewCubeProvider("").Resolve(context.Background(), provider.Request{
		Annotations: map[string]string{
			"cube.dev/template-id": "tpl-base",
			"cube.dev/vcpu":        "2",
			"cube.dev/ram-mb":      "2048",
			"cube.dev/disk-mb":     "1G",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "cube.dev/image") {
		t.Fatalf("want incomplete appendix error, got %v", err)
	}
}

func TestCubeProviderRejectsRamMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/templates/resolve":
			_, _ = w.Write([]byte(`{"template_id":"tpl-ready","vcpu":2,"ram_mb":2000}`))
		case r.Method == http.MethodGet && r.URL.Path == "/templates/tpl-ready":
			_, _ = w.Write([]byte(`{"createRequest":{"annotations":{"cube.master.rootfs.writable_layer_size":"1G"}}}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	_, err := NewCubeProvider(srv.URL).Resolve(context.Background(), provider.Request{
		Annotations: withAppendix(map[string]string{
			"cube.dev/template-id": "tpl-ready",
			"cube.dev/vcpu":        "2",
			"cube.dev/ram-mb":      "512",
			"cube.dev/disk-mb":     "1G",
		}),
	})
	if err == nil || !strings.Contains(err.Error(), "cube.dev/ram-mb") {
		t.Fatalf("want ram mismatch, got %v", err)
	}
}

func TestCubeProviderAcceptsSandboxCriTemplate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/templates/resolve":
			_, _ = w.Write([]byte(`{"template_id":"tpl-ready","vcpu":2,"ram_mb":2048}`))
		case r.Method == http.MethodGet && r.URL.Path == "/templates/tpl-ready":
			_, _ = w.Write([]byte(`{"createRequest":{"annotations":{"cube.master.rootfs.writable_layer_size":"1G"}}}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := NewCubeProvider(srv.URL).Resolve(context.Background(), provider.Request{
		Annotations: withAppendix(map[string]string{
			provider.AnnTemplate: "ready",
		}),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.Annotations[annCubeTemplate] != "tpl-ready" {
		t.Fatalf("annotations = %v", result.Annotations)
	}
}

func TestCubeProviderFillsDiskWhenSpecPresent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/templates/resolve":
			_, _ = w.Write([]byte(`{"template_id":"tpl-ready","vcpu":2,"ram_mb":2048}`))
		case r.Method == http.MethodGet && r.URL.Path == "/templates/tpl-ready":
			_, _ = w.Write([]byte(`{
				"template_id":"tpl-ready",
				"createRequest":{
					"annotations":{"cube.master.rootfs.writable_layer_size":"2G"}
				}
			}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	result, err := NewCubeProvider(srv.URL).Resolve(context.Background(), provider.Request{
		Annotations: withAppendix(map[string]string{
			"cube.dev/template-id": "tpl-ready",
			"cube.dev/vcpu":        "2",
			"cube.dev/ram-mb":      "2048",
		}),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.Annotations["cube.dev/disk-mb"] != "2G" {
		t.Fatalf("annotations = %v", result.Annotations)
	}
}

func TestCubeProviderUsesResolveDiskWhenPresent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/templates/resolve" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"template_id":"tpl-ready","vcpu":2,"ram_mb":2048,"disk_mb":"1024Mi"}`))
	}))
	defer srv.Close()

	result, err := NewCubeProvider(srv.URL).Resolve(context.Background(), provider.Request{
		Template:    "ready",
		Annotations: withAppendix(nil),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.Annotations["cube.dev/disk-mb"] != "1024Mi" {
		t.Fatalf("annotations = %v", result.Annotations)
	}
}

func TestCubeProviderTeamID(t *testing.T) {
	const configured = "22222222-2222-2222-2222-222222222222"
	const fromRequest = "11111111-1111-1111-1111-111111111111"
	spec := withAppendix(map[string]string{
		"cube.dev/template-id": "tpl-base",
		"cube.dev/vcpu":        "2",
		"cube.dev/ram-mb":      "2048",
		"cube.dev/disk-mb":     "1G",
	})
	resolve := func(extra map[string]string) map[string]string {
		t.Helper()
		anns := map[string]string{}
		for k, v := range spec {
			anns[k] = v
		}
		for k, v := range extra {
			anns[k] = v
		}
		result, err := NewCubeProvider("").Resolve(context.Background(), provider.Request{
			Annotations: anns,
		})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		return result.Annotations
	}

	t.Run("nil uuid when unset", func(t *testing.T) {
		t.Setenv("CUBE_TEAM_ID", "")
		if got := resolve(nil)[annE2BTeamID]; got != nilTeamID {
			t.Fatalf("team-id = %q", got)
		}
	})
	t.Run("configured uuid", func(t *testing.T) {
		t.Setenv("CUBE_TEAM_ID", configured)
		if got := resolve(map[string]string{annE2BTeamID: "team-1"})[annE2BTeamID]; got != configured {
			t.Fatalf("team-id = %q", got)
		}
	})
	t.Run("request uuid wins", func(t *testing.T) {
		t.Setenv("CUBE_TEAM_ID", configured)
		if got := resolve(map[string]string{annE2BTeamID: fromRequest})[annE2BTeamID]; got != fromRequest {
			t.Fatalf("team-id = %q", got)
		}
	})
	t.Run("invalid configured uuid falls back", func(t *testing.T) {
		t.Setenv("CUBE_TEAM_ID", "default")
		if got := resolve(nil)[annE2BTeamID]; got != nilTeamID {
			t.Fatalf("team-id = %q", got)
		}
	})
}

func TestDiskFromTemplatePayload(t *testing.T) {
	disk, err := diskFromTemplatePayload([]byte(`{
		"createRequest":{
			"volumes":[{"volumeSource":{"emptyDir":{"sizeLimit":"940Mi"}}}]
		}
	}`))
	if err != nil || disk != "940Mi" {
		t.Fatalf("disk=%q err=%v", disk, err)
	}
}
