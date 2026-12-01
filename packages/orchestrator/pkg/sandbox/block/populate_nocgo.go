//go:build !cgo

package block

// PopulateCopy faults dst in for writing and copies src, if any, into it; a memory fault in the copy is EFAULT.
func PopulateCopy(dst, src []byte) error {
	return populateCopyGo(dst, src)
}
