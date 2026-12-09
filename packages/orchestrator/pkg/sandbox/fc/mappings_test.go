//go:build linux

package fc

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The consume walk is where a region-edge trim would silently skip bytes:
// the accounting must use the delivered span, never the piece's full
// length, or the tail beyond the edge is written by no one.
func TestAdvanceWritten(t *testing.T) {
	t.Parallel()

	p := func(n int) []byte { return make([]byte, n) }

	t.Run("full batch no trims", func(t *testing.T) {
		t.Parallel()
		pieces := [][]byte{p(10), p(20), p(30)}
		offs := []int64{0, 100, 200}

		advance := advanceWritten(pieces, offs, []int{10, 20, 30}, 60)

		assert.Equal(t, 3, advance)
		assert.Equal(t, 10, len(pieces[0]))
		assert.Equal(t, 30, len(pieces[2]))
		assert.Equal(t, int64(200), offs[2])
	})

	t.Run("region-trimmed piece keeps its tail", func(t *testing.T) {
		t.Parallel()
		// The middle piece crosses a region edge: 6 of its 10 bytes were
		// deliverable, and the write covered the whole batch.
		pieces := [][]byte{p(10), p(10), p(20)}
		offs := []int64{0, 100, 200}

		advance := advanceWritten(pieces, offs, []int{10, 6, 20}, 36)

		// The walk must stop AT the trimmed piece — advancing past it
		// is what would drop its undelivered 4-byte tail.
		assert.Equal(t, 1, advance)
		assert.Equal(t, 4, len(pieces[1]), "the tail beyond the region edge stays")
		assert.Equal(t, int64(106), offs[1], "the tail resumes at the edge")
		assert.Equal(t, 20, len(pieces[2]), "later pieces are re-delivered idempotently")
		assert.Equal(t, int64(200), offs[2])
	})

	t.Run("short write mid piece", func(t *testing.T) {
		t.Parallel()
		pieces := [][]byte{p(10), p(10)}
		offs := []int64{0, 100}

		advance := advanceWritten(pieces, offs, []int{10, 10}, 13)

		assert.Equal(t, 1, advance)
		assert.Equal(t, 7, len(pieces[1]))
		assert.Equal(t, int64(103), offs[1])
	})

	t.Run("short write at piece boundary", func(t *testing.T) {
		t.Parallel()
		pieces := [][]byte{p(10), p(10)}
		offs := []int64{0, 100}

		advance := advanceWritten(pieces, offs, []int{10, 10}, 10)

		assert.Equal(t, 1, advance)
		assert.Equal(t, 10, len(pieces[1]))
		assert.Equal(t, int64(100), offs[1])
	})

	t.Run("short write inside a trimmed piece", func(t *testing.T) {
		t.Parallel()
		// The write cut the trimmed span itself: 4 of the 6 deliverable
		// bytes landed; the piece still owes 2 of the span plus its
		// 4-byte tail beyond the edge.
		pieces := [][]byte{p(10)}
		offs := []int64{0}

		advance := advanceWritten(pieces, offs, []int{6}, 4)

		assert.Equal(t, 0, advance)
		assert.Equal(t, 6, len(pieces[0]))
		assert.Equal(t, int64(4), offs[0])
	})
}

// Touched marks the writer at the first write attempt, before the syscall:
// a write that then fails may still have landed bytes, so the flag errs on
// the side of "memory changed".
func TestGuestMemWriterTouched(t *testing.T) {
	t.Parallel()

	w := &GuestMemWriter{}
	assert.False(t, w.Touched())

	// The write fails — no mappings — but the attempt is what counts.
	_ = w.WriteAt([]byte{1}, 0)
	assert.True(t, w.Touched())
}
