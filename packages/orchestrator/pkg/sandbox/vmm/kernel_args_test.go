package vmm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCmdlineArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		fragment string
		want     map[string]string
		wantErr  bool
	}{
		{name: "empty is nothing", fragment: "", want: nil},
		{name: "whitespace only is nothing", fragment: "   \t ", want: nil},
		{name: "one parameter", fragment: "psi=1", want: map[string]string{"psi": "1"}},
		{
			name:     "several parameters",
			fragment: "psi=1 systemd.unified_cgroup_hierarchy=1 nokaslr",
			want: map[string]string{
				"psi":                              "1",
				"systemd.unified_cgroup_hierarchy": "1",
				"nokaslr":                          "",
			},
		},
		{
			name:     "value containing equals",
			fragment: "foo=a=b",
			want:     map[string]string{"foo": "a=b"},
		},
		{name: "empty name", fragment: "=x", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseCmdlineArgs(tt.fragment)
			if tt.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestValidateCmdlineArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]string
		wantErr bool
	}{
		{name: "nil is fine", args: nil},
		{name: "empty is fine", args: map[string]string{}},
		{
			name: "guest tuning knobs are fine",
			args: map[string]string{
				"psi":                              "1",
				"systemd.unified_cgroup_hierarchy": "1",
				"nokaslr":                          "",
			},
		},
		{name: "init reserved", args: map[string]string{"init": "/x"}, wantErr: true},
		{name: "clocksource reserved", args: map[string]string{"clocksource": "tsc"}, wantErr: true},
		{name: "root reserved", args: map[string]string{"root": "/dev/x"}, wantErr: true},
		{name: "ip reserved", args: map[string]string{"ip": "1.2.3.4"}, wantErr: true},
		{name: "console reserved", args: map[string]string{"console": "ttyAMA0"}, wantErr: true},
		{name: "rootflags reserved", args: map[string]string{"rootflags": "ro"}, wantErr: true},
		{name: "panic reserved", args: map[string]string{"panic": "0"}, wantErr: true},
		{name: "reboot reserved", args: map[string]string{"reboot": "t"}, wantErr: true},
		{name: "loglevel reserved", args: map[string]string{"loglevel": "7"}, wantErr: true},
		{name: "quiet reserved", args: map[string]string{"quiet": ""}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateCmdlineArgs(tt.args)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
