package featureflags

import (
	"fmt"
	"sync"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
)

type flagKind int

const (
	boolFlagKind flagKind = iota
	intFlagKind
	stringFlagKind
	jsonFlagKind
)

// flagKinds holds the value kind of every defined flag by key, so a value set
// by key can be checked: the SDK quietly returns the fallback for an unknown
// key or a value of the wrong type.
var flagKinds sync.Map

// ValidateFlagOverride reports whether value can be set on the flag with key.
func ValidateFlagOverride(key string, value ldvalue.Value) error {
	kind, ok := flagKinds.Load(key)
	if !ok {
		return fmt.Errorf("unknown flag %q", key)
	}

	var want string
	switch kind.(flagKind) {
	case boolFlagKind:
		if !value.IsBool() {
			want = "a bool"
		}
	case intFlagKind:
		if !value.IsInt() {
			want = "an integer"
		}
	case stringFlagKind:
		if !value.IsString() {
			want = "a string"
		}
	case jsonFlagKind:
	}
	if want != "" {
		return fmt.Errorf("flag %q takes %s, got %s", key, want, value.JSONString())
	}

	return nil
}

// OverridesApply reports whether Override* calls take effect, which they do
// only without LAUNCH_DARKLY_API_KEY.
func OverridesApply() bool {
	return launchDarklyApiKey == ""
}

// OverrideFlagByKey forces the flag with the given key to a value in the offline store.
// Only takes effect when LAUNCH_DARKLY_API_KEY is not set: in dev and CLI tools, and in
// an orchestrator run without LaunchDarkly that sets flags with E2B_FF_OVERRIDES.
func OverrideFlagByKey(key string, value ldvalue.Value) {
	builder := launchDarklyOfflineStore.Flag(key).ValueForAll(value)
	launchDarklyOfflineStore.Update(builder)
}

var (
	// UffdMinorFlag backs huge page guest memory with a memfd (as use-memfd
	// does) and makes the UFFD handler write each page into its own mapping
	// of it and map it with UFFDIO_CONTINUE instead of UFFDIO_COPY, whose
	// kernel copy is slow on arm64. Needs a Firecracker build with the memfd
	// backend, which registers such memory for minor faults.
	UffdMinorFlag = NewBoolFlag("uffd-minor", false)

	// MemfdExportSkipUnchangedFlag compares the dirty blocks of the memfd with
	// the memory the sandbox was resumed from and leaves out the blocks that did
	// not change (pages the guest only read). With the background copy the
	// comparison runs on the copy goroutine, off the Pause. Not applied when
	// memfile dedup is on, which compares the same pages itself. Off by
	// default, so a deployment that turns on use-memfd keeps upstream export.
	MemfdExportSkipUnchangedFlag = NewBoolFlag("memfd-export-skip-unchanged", false)
)
