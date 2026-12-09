package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/e2b/e2b-webhook/providers"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 通过实际 Provider 和 HTTP 模板桩验证准入结果，不访问集群或真实 Runtime。
func TestAgentENVAdmissionWithTemplateAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("X-API-Key") != "test-key" {
			t.Error("模板 API 请求不符合只读鉴权契约")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/templates/aliases/alias":
			_, _ = w.Write([]byte(`{"templateID":"canonical"}`))
		case "/templates/canonical":
			_, _ = w.Write([]byte(`{"templateID":"canonical","builds":[{"buildID":"canonical","status":"ready","cpuCount":2,"memoryMB":1024}]}`))
		case "/templates/building":
			_, _ = w.Write([]byte(`{"templateID":"building","builds":[{"buildID":"new-build","status":"building"}]}`))
		case "/templates/aliases/auth-failed":
			w.WriteHeader(http.StatusUnauthorized)
		case "/templates/aliases/unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("AGENTENV_API_URL", server.URL)
	t.Setenv("AGENTENV_API_KEY", "test-key")
	e2b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("AgentENV 准入请求访问了 E2B API")
		http.Error(w, "wrong API", http.StatusInternalServerError)
	}))
	defer e2b.Close()
	matcher, err := buildMatcher(providers.NewSandboxTransformer(e2b.URL, "e2b-key", time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, runtimeClass, template, denial string
	}{
		{"ready-alias", "agentenv", "alias", ""},
		{"canonical", "agentenv", "canonical", ""},
		{"missing-annotation", "agentenv", "", "annotation sandbox.cri/template is required"},
		{"unknown-template", "agentenv", "no-such-template", "HTTP 404"},
		{"building-template", "agentenv", "building", "not ready"},
		{"auth-failed", "agentenv", "auth-failed", "HTTP 401"},
		{"api-unavailable", "agentenv", "unavailable", "HTTP 503"},
		{"unregistered-runtime", "unregistered", "alias", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"sandbox.cri/template": tc.template}},
				Spec:       corev1.PodSpec{RuntimeClassName: &tc.runtimeClass, Containers: []corev1.Container{{Name: "main"}}},
			}
			response := admitPod(newPodReview(admissionv1.Create, pod), matcher)
			if tc.denial == "" && !response.Allowed {
				t.Fatalf("应放行，准入结果: %+v", response)
			}
			if tc.denial != "" && (response.Allowed || response.Result == nil ||
				!strings.Contains(response.Result.Message, "agentenv template resolution failed:") ||
				!strings.Contains(response.Result.Message, tc.denial)) {
				t.Fatalf("应因 %q 拒绝，准入结果: %+v", tc.denial, response)
			}
			if tc.denial == "" && tc.runtimeClass == "agentenv" {
				var operations []patchOperation
				if err := json.Unmarshal(response.Patch, &operations); err != nil || len(operations) < 2 {
					t.Fatalf("应补齐资源并固定模板: %s %v", response.Patch, err)
				}
				patch := string(response.Patch)
				for _, want := range []string{`"cpu":"2"`, `"memory":"1Gi"`, `aenv.dev~1admitted-template`, `"value":"canonical"`, `sandbox.cri~1backend`} {
					if !strings.Contains(patch, want) {
						t.Fatalf("缺少 %q: %s", want, patch)
					}
				}
				if strings.Contains(patch, "sandbox.cri~1template") {
					t.Fatalf("不应覆盖用户的模板注解: %s", patch)
				}
			} else if len(response.Patch) != 0 {
				t.Fatalf("不应修改对象: %s", response.Patch)
			}
		})
	}
	t.Run("resource-mismatch", func(t *testing.T) {
		handler := "agentenv"
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"sandbox.cri/template": "alias"}},
			Spec: corev1.PodSpec{RuntimeClassName: &handler, Containers: []corev1.Container{{
				Name: "main",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("500m"),
				}},
			}}},
		}
		response := admitPod(newPodReview(admissionv1.Create, pod), matcher)
		if response.Allowed || response.Result == nil || !strings.Contains(response.Result.Message, "template requires 2") {
			t.Fatalf("资源不匹配应拒绝: %+v", response)
		}
	})

	t.Run("batchsandbox", func(t *testing.T) {
		raw := []byte(`{
			"apiVersion": "sandbox.opensandbox.io/v1alpha1",
			"kind": "BatchSandbox",
			"spec": {"template": {
				"metadata": {"annotations": {"sandbox.cri/template": "alias"}},
				"spec": {"runtimeClassName": "agentenv"}
			}}
		}`)
		response := admitBatchSandbox(newAdmissionReview("BatchSandbox", admissionv1.Create, raw), matcher)
		if !response.Allowed {
			t.Fatalf("准入失败: %+v", response)
		}
		patch := string(response.Patch)
		for _, want := range []string{`sandbox.cri~1backend`, `aenv.dev~1admitted-template`, `"value":"canonical"`} {
			if !strings.Contains(patch, want) {
				t.Fatalf("缺少 %q: %s", want, patch)
			}
		}
		if strings.Contains(patch, "sandbox.cri~1template") {
			t.Fatalf("不应覆盖用户的模板注解: %s", patch)
		}
	})
}

func TestAgentENVProviderDisabledWithoutAPIURL(t *testing.T) {
	t.Setenv("AGENTENV_API_URL", "")
	t.Setenv("AGENTENV_API_KEY", "unused-key")
	matcher, err := buildMatcher(providers.NewSandboxTransformer("http://example.invalid", "e2b-key", time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := matcher.Resolve("agentenv"); ok {
		t.Fatal("未配置 AgentENV API 时注册了 AgentENV Provider")
	}
	for _, handler := range []string{"e2b", "android"} {
		if _, ok := matcher.Resolve(handler); !ok {
			t.Fatalf("缺少原有 Provider %s", handler)
		}
	}
}
