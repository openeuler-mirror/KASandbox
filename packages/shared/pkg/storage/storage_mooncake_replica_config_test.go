package storage

import (
	"strings"
	"testing"
)

func TestParseMooncakeReplicaNum(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
		want  int
	}{
		{name: "unset or empty", value: "", want: 1},
		{name: "whitespace only", value: " \t\n", want: 1},
		{name: "single replica", value: "1", want: 1},
		{name: "multiple replicas", value: "2", want: 2},
		{name: "surrounding whitespace", value: " \t2 \n", want: 2},
		{name: "upper bound", value: "64", want: 64},
		{name: "upper bound with whitespace", value: " 64 ", want: 64},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseMooncakeReplicaNum(tt.value)
			if err != nil || got != tt.want {
				t.Fatalf("parseMooncakeReplicaNum(%q) = (%d, %v), want (%d, nil)", tt.value, got, err, tt.want)
			}
		})
	}
}

func TestParseMooncakeReplicaNumRejectsInvalidValues(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"0", "-1", "65", " 65 ", "2147483647", "9223372036854775807", "9223372036854775808", "two", "2.0", "2 3"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()

			got, err := parseMooncakeReplicaNum(value)
			if err == nil || !strings.Contains(err.Error(), "MOONCAKE_REPLICA_NUM") {
				t.Fatalf("parseMooncakeReplicaNum(%q) error = %v, want a configuration error", value, err)
			}
			if got != 0 {
				t.Fatalf("parseMooncakeReplicaNum(%q) = %d, want 0 on error", value, got)
			}
		})
	}
}
