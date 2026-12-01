//go:build !cgo

package block

// PopulateCopy faults in the pages of dst for writing and copies src into it,
// or only faults them in for an empty src. A memory fault in the copy is
// returned as EFAULT.
func PopulateCopy(dst, src []byte) error {
	return populateCopyGo(dst, src)
}
