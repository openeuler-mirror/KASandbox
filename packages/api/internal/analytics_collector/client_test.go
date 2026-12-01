package analyticscollector

import (
	"context"
	"testing"
)

func TestNewAnalyticsHostValidation(t *testing.T) {
	for _, tt := range []struct {
		host    string
		enabled bool
	}{
		{"", false},
		{"http://localhost:2901", false},
		{"localhost:2901", false},
		{"collector.example.com/path", false},
		{"collector.example.com", true},
	} {
		t.Run(tt.host, func(t *testing.T) {
			a, err := NewAnalytics(context.Background(), tt.host, "")
			if err != nil {
				t.Fatalf("NewAnalytics(%q) error: %v", tt.host, err)
			}
			defer a.Close()

			if enabled := a.client != nil; enabled != tt.enabled {
				t.Fatalf("NewAnalytics(%q) enabled = %v, want %v", tt.host, enabled, tt.enabled)
			}
		})
	}
}
