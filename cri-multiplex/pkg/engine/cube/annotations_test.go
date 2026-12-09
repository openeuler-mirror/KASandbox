package cube

import (
	"strings"
	"testing"
)

func TestColdSpecReadsSandboxCriFallback(t *testing.T) {
	spec, err := coldSpecFromAnnotations(map[string]string{
		"sandbox.cri/template":  "tpl-public",
		"sandbox.cri/vcpu":      "2",
		"sandbox.cri/memory-mb": "2048",
		"sandbox.cri/disk-mb":   "1024",
	})
	if err != nil {
		t.Fatalf("coldSpecFromAnnotations: %v", err)
	}
	if spec.TemplateID != "tpl-public" || spec.CPU != "2" || spec.Memory != "2048Mi" || spec.DiskLimit != "1024Mi" {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestColdSpecPrefersCubeDevKeys(t *testing.T) {
	spec, err := coldSpecFromAnnotations(map[string]string{
		annTemplateID:          "tpl-private",
		annVCPU:                "4",
		annRAMMB:               "4096",
		"sandbox.cri/template": "tpl-public",
		"sandbox.cri/vcpu":     "2",
	})
	if err != nil {
		t.Fatalf("coldSpecFromAnnotations: %v", err)
	}
	if spec.TemplateID != "tpl-private" || spec.CPU != "4" || spec.Memory != "4096Mi" {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestColdSpecRequiresTemplate(t *testing.T) {
	_, err := coldSpecFromAnnotations(map[string]string{annVCPU: "2", annRAMMB: "2048"})
	if err == nil || !strings.Contains(err.Error(), "template") {
		t.Fatalf("error = %v", err)
	}
}
