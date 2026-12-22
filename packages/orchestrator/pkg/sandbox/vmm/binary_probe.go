package vmm

import (
	"bytes"
	"os"
	"strings"
	"sync"
)

// binaryMarkers caches what BinaryHas found, by binary and markers: builds of one version differ in features.
var binaryMarkers sync.Map

type binaryMarkerKey struct {
	path    string
	size    int64
	mtime   int64
	markers string
}

type binaryProbe struct {
	once  sync.Once
	found bool
}

// BinaryHas reports whether the VMM binary at path contains all markers, read once per path, size and mtime.
func BinaryHas(path string, markers ...string) bool {
	if len(markers) == 0 {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	markerKey := markers[0]
	if len(markers) > 1 {
		markerKey = strings.Join(markers, "\x00")
	}
	key := binaryMarkerKey{path: path, size: info.Size(), mtime: info.ModTime().UnixNano(), markers: markerKey}
	v, ok := binaryMarkers.Load(key)
	if !ok {
		v, _ = binaryMarkers.LoadOrStore(key, &binaryProbe{})
	}
	probe := v.(*binaryProbe)
	probe.once.Do(func() {
		data, err := os.ReadFile(path)
		if err != nil {
			// Do not cache a failed read either: the next start reads again.
			binaryMarkers.CompareAndDelete(key, probe)

			return
		}
		for _, m := range markers {
			if !bytes.Contains(data, []byte(m)) {
				return
			}
		}
		probe.found = true
	})

	return probe.found
}
