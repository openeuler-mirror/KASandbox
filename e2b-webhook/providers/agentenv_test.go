package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/e2b/e2b-webhook/provider"
)

type fakeAgentENVResolver struct {
	resolution  string
	err         error
	templateRef string
	calls       int
}

func (f *fakeAgentENVResolver) ResolveTemplate(_ context.Context, templateRef string) (ResolvedAgentENVTemplate, error) {
	f.calls++
	f.templateRef = templateRef
	return ResolvedAgentENVTemplate{ID: f.resolution}, f.err
}

func TestAgentENVProviderResolveKeepsTemplateAlias(t *testing.T) {
	resolver := &fakeAgentENVResolver{
		resolution: "tpl-canonical",
	}
	providerUnderTest := NewAgentENVProvider(resolver)

	result, err := providerUnderTest.Resolve(context.Background(), provider.Request{
		Kind: "Pod",
		Annotations: map[string]string{
			provider.AnnTemplate: "team/demo-alias",
		},
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolver.templateRef != "team/demo-alias" {
		t.Fatalf("template ref = %q", resolver.templateRef)
	}
	if result.RuntimeClass != agentENVProviderName {
		t.Fatalf("runtimeClass = %q", result.RuntimeClass)
	}
	if result.Annotations[provider.AnnBackend] != agentENVProviderName || result.Annotations[provider.AnnTemplate] != "tpl-canonical" {
		t.Fatalf("unified annotations = %v", result.Annotations)
	}
}

func TestAgentENVProviderResolveKeepsCanonicalTemplate(t *testing.T) {
	resolver := &fakeAgentENVResolver{
		resolution: "tpl-canonical",
	}
	providerUnderTest := NewAgentENVProvider(resolver)

	result, err := providerUnderTest.Resolve(context.Background(), provider.Request{
		Annotations: map[string]string{provider.AnnTemplate: "tpl-canonical"},
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if result.Annotations[provider.AnnBackend] != agentENVProviderName || result.Annotations[provider.AnnTemplate] != "tpl-canonical" {
		t.Fatalf("unified annotations = %v", result.Annotations)
	}
}

func TestAgentENVProviderRejectsMissingTemplate(t *testing.T) {
	providerUnderTest := NewAgentENVProvider(&fakeAgentENVResolver{})
	_, err := providerUnderTest.Resolve(context.Background(), provider.Request{
		Kind: "BatchSandbox",
	})
	if err == nil || !strings.Contains(err.Error(), provider.AnnTemplate) {
		t.Fatalf("error = %v, want missing template error", err)
	}
}

func TestAgentENVProviderPropagatesResolverError(t *testing.T) {
	want := errors.New("template API unavailable")
	providerUnderTest := NewAgentENVProvider(&fakeAgentENVResolver{err: want})
	_, err := providerUnderTest.Resolve(context.Background(), provider.Request{
		Annotations: map[string]string{provider.AnnTemplate: "demo"},
	})
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestAgentENVTemplateResolverResolvesAlias(t *testing.T) {
	const apiKey = "test-api-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != apiKey {
			t.Errorf("X-API-Key = %q", r.Header.Get("X-API-Key"))
		}
		switch r.URL.Path {
		case "/templates/aliases/demo-alias":
			_, _ = w.Write([]byte(`{"templateID":"tpl-canonical"}`))
		case "/templates/tpl-canonical":
			_, _ = w.Write([]byte(`{"templateID":"tpl-canonical","builds":[{"buildID":"build-old","status":"ready","createdAt":"2026-01-01T00:00:00Z"},{"buildID":"build-new","status":"ready","createdAt":"2026-02-01T00:00:00Z"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	resolver, err := NewAgentENVTemplateResolver(server.URL, apiKey, time.Second)
	if err != nil {
		t.Fatalf("NewAgentENVTemplateResolver: %v", err)
	}
	resolved, err := resolver.ResolveTemplate(context.Background(), "demo-alias")
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if resolved.ID != "tpl-canonical" {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestAgentENVTemplateResolverFallsBackToDirectTemplateID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/templates/aliases/tpl-direct":
			http.NotFound(w, r)
		case "/templates/tpl-direct":
			_, _ = w.Write([]byte(`{"templateID":"tpl-direct","builds":[{"buildID":"build-ready","status":"ready","createdAt":"2026-01-01T00:00:00Z"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	resolver, err := NewAgentENVTemplateResolver(server.URL, "", time.Second)
	if err != nil {
		t.Fatalf("NewAgentENVTemplateResolver: %v", err)
	}
	resolved, err := resolver.ResolveTemplate(context.Background(), "tpl-direct")
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if resolved.ID != "tpl-direct" {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestAgentENVTemplateResolverRejectsUnreadyLatestBuild(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/templates/aliases/demo":
			_, _ = w.Write([]byte(`{"templateID":"tpl-canonical"}`))
		case "/templates/tpl-canonical":
			_, _ = w.Write([]byte(`{"templateID":"tpl-canonical","builds":[{"buildID":"build-old","status":"ready","createdAt":"2026-01-01T00:00:00Z"},{"buildID":"build-new","status":"building","createdAt":"2026-02-01T00:00:00Z"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	resolver, err := NewAgentENVTemplateResolver(server.URL, "", time.Second)
	if err != nil {
		t.Fatalf("NewAgentENVTemplateResolver: %v", err)
	}
	_, err = resolver.ResolveTemplate(context.Background(), "demo")
	if err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("error = %v, want not ready", err)
	}
}
