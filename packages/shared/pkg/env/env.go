package env

import (
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

var environment = GetEnv("ENVIRONMENT", "prod")

func IsLocal() bool {
	return environment == "local"
}

func IsDevelopment() bool {
	return environment == "dev" || environment == "local"
}

func IsDebug() bool {
	return GetEnv("E2B_DEBUG", "false") == "true"
}

func GetEnv(key, defaultValue string) string {
	value := os.Getenv(key)
	if len(value) == 0 {
		return defaultValue
	}

	return value
}

func GetEnvAsInt(key string, defaultValue int) (int, error) {
	if v := os.Getenv(key); v != "" {
		value, err := strconv.Atoi(v)
		if err != nil {
			return defaultValue, err
		}

		return value, nil
	}

	return defaultValue, nil
}

// SwitchValues are the values an on/off switch takes, compared case-insensitively with surrounding spaces ignored:
// true turns it on and false turns it off; 1/yes/on and 0/no/off are kept for older configurations. An unset or
// empty switch is off.
var SwitchValues = struct{ On, Off []string }{
	On:  []string{"true", "1", "yes", "on"},
	Off: []string{"false", "0", "no", "off", ""},
}

// SwitchValueOn reports whether value turns an on/off switch on. Any value that is none of SwitchValues leaves it off.
func SwitchValueOn(value string) bool {
	v := strings.ToLower(strings.TrimSpace(value))
	for _, on := range SwitchValues.On {
		if v == on {
			return true
		}
	}

	return false
}

// LegacySwitchNames maps the switches renamed when the start chain was shared with StratoVirt to their former
// E2B_FC_ names, which existing configurations still set.
var LegacySwitchNames = map[string]string{
	"E2B_VMM_SPAWNER":       "E2B_FC_SPAWNER",
	"E2B_VMM_SETPGID":       "E2B_FC_SETPGID",
	"E2B_VMM_EXIT_NETPOLL":  "E2B_FC_EXIT_NETPOLL",
	"E2B_VMM_DIRECT_HELPER": "E2B_FC_DIRECT_HELPER",
	"E2B_VMM_SLIM_MOUNT_NS": "E2B_FC_SLIM_MOUNT_NS",
	"E2B_VMM_PREPARE_VM":    "E2B_FC_PREPARE_VM",

	"E2B_PAUSE_DEFER_VMM_EXIT": "E2B_PAUSE_DEFER_FC_EXIT",
}

// SwitchValue returns the value of the switch key, or, when key is unset or empty, the value of its former name.
func SwitchValue(key string) string {
	if v := os.Getenv(key); strings.TrimSpace(v) != "" {
		return v
	}
	if old, ok := LegacySwitchNames[key]; ok {
		return os.Getenv(old)
	}

	return ""
}

// SwitchOn reports whether the on/off switch key (or its former name, see SwitchValue) is on, see SwitchValueOn.
func SwitchOn(key string) bool {
	return SwitchValueOn(SwitchValue(key))
}

func GetNodeID() string {
	return utils.RequiredEnv("NODE_ID", "Node ID of the instance node is required")
}

func LogsCollectorAddress() string {
	return os.Getenv("LOGS_COLLECTOR_ADDRESS")
}

// ValidLogsCollectorAddress returns the sandbox log collector address only when
// it is a usable absolute HTTP(S) URL. Sandbox log forwarding is optional: an
// empty value disables it, and a malformed value (e.g. missing scheme like
// "host:port") is treated as unconfigured rather than producing a failed
// request per log line. Surrounding whitespace is ignored, as the log route
// resolver does. The returned bool reports whether forwarding should be
// enabled.
func ValidLogsCollectorAddress() (string, bool) {
	addr := strings.TrimSpace(os.Getenv("LOGS_COLLECTOR_ADDRESS"))
	if addr == "" {
		return "", false
	}

	u, err := url.Parse(addr)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}

	return addr, true
}
