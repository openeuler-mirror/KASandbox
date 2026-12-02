package nbd

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

var errBackendRead = errors.New("backend read failed")

type failingReadProvider struct{}

func (failingReadProvider) ReadAt(context.Context, []byte, int64) (int, error) {
	return 0, errBackendRead
}

func (failingReadProvider) Size(context.Context) (int64, error) { return 1 << 20, nil }

func (failingReadProvider) WriteAt(p []byte, _ int64) (int, error) { return len(p), nil }

func TestDispatchReportsFailedReads(t *testing.T) {
	kernel, server := net.Pipe()
	defer kernel.Close()

	d := NewDispatch(server, failingReadProvider{})
	reported := make(chan error, 1)
	d.SetReadErrorHandler(func(err error) { reported <- err })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = d.Handle(ctx) }()

	req := make([]byte, 28)
	binary.BigEndian.PutUint32(req[0:], NBDRequestMagic)
	binary.BigEndian.PutUint32(req[4:], NBDCmdRead)
	binary.BigEndian.PutUint64(req[8:], 42)
	binary.BigEndian.PutUint64(req[16:], 4096)
	binary.BigEndian.PutUint32(req[24:], 4096)
	if err := kernel.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := kernel.Write(req); err != nil {
		t.Fatal(err)
	}

	resp := make([]byte, 16)
	if _, err := io.ReadFull(kernel, resp); err != nil {
		t.Fatal(err)
	}
	if magic := binary.BigEndian.Uint32(resp[0:]); magic != NBDResponseMagic {
		t.Fatalf("response magic = %#x", magic)
	}
	if code := binary.BigEndian.Uint32(resp[4:]); code == 0 {
		t.Fatal("failed read was answered with success")
	}
	if handle := binary.BigEndian.Uint64(resp[8:]); handle != 42 {
		t.Fatalf("response handle = %d, want 42", handle)
	}

	select {
	case err := <-reported:
		if !errors.Is(err, errBackendRead) {
			t.Fatalf("reported error = %v, want it to wrap the backend error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read error handler was not called")
	}
}
