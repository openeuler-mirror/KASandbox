//go:build linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The tap keeper (`--tap-keeper`) holds the tap queue of every network slot. The last close of a queue, as in a
// Firecracker exit, runs tun_detach, which waits for an expedited RCU grace period under rtnl; with the queue held
// here, the exit only drops a reference and the next Firecracker of the slot reuses the queue.
//
// Each request on the SOCK_SEQPACKET connection at fd 3 gets one reply, "ERR <reason>" on error:
//
//	O <slot> <netns path> <tap name>  open and configure a queue in that netns, reply "OK <fd>" (for pidfd_getfd)
//	C <slot>                          close the slot's queue, reply "OK"
//	R                                 with SCM_RIGHTS: close the passed sockets after passedFDCloseDelay, reply "OK"
//
// The keeper exits, closing what it holds, when the connection closes.
const (
	tapKeeperSockFD = 3
	tapQueueFlags   = unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR
	// tapVnetHdrSize is the sizeof(struct virtio_net_hdr_v1) Firecracker sets.
	tapVnetHdrSize = 12
)

func tapKeeperMain(args []string) {
	fs := flag.NewFlagSet("tap-keeper", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	offload := fs.Int("offload", 0, "TUNSETOFFLOAD flags to set on each queue")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "fc-netns-exec: tap-keeper: %v\n", err)
		os.Exit(2)
	}
	held := map[int]int{}
	buf := make([]byte, 4096)
	oob := make([]byte, unix.CmsgSpace(4*maxPassedFDs))
	for {
		n, oobn, _, _, err := unix.Recvmsg(tapKeeperSockFD, buf, oob, unix.MSG_CMSG_CLOEXEC)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n == 0 {
			os.Exit(0)
		}
		passed := passedFDs(oob[:oobn])
		var reply string
		if string(buf[:n]) == "R" {
			reply = closeLater(passed, passedFDCloseDelay)
		} else {
			closeFDs(passed)
			reply = handleTapKeeperRequest(held, string(buf[:n]), *offload)
		}
		if _, err := unix.Write(tapKeeperSockFD, []byte(reply)); err != nil {
			os.Exit(0)
		}
	}
}

const maxPassedFDs = 8

// passedFDCloseDelay outlasts the fork-to-exec window of a Firecracker start that copied a passed socket, so the
// keeper's close is the last one and the release (for netfilter, an RCU grace period) never runs in a start.
const passedFDCloseDelay = time.Second

func passedFDs(oob []byte) []int {
	if len(oob) == 0 {
		return nil
	}
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil
	}
	var fds []int
	for i := range msgs {
		if rights, err := unix.ParseUnixRights(&msgs[i]); err == nil {
			fds = append(fds, rights...)
		}
	}

	return fds
}

func closeLater(fds []int, delay time.Duration) string {
	if len(fds) == 0 {
		return "ERR no descriptor passed"
	}
	time.AfterFunc(delay, func() { closeFDs(fds) })

	return "OK"
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		unix.Close(fd)
	}
}

func handleTapKeeperRequest(held map[int]int, req string, offload int) string {
	fields := strings.Fields(req)
	if len(fields) < 2 {
		return "ERR malformed request"
	}
	slot, err := strconv.Atoi(fields[1])
	if err != nil {
		return "ERR malformed slot"
	}
	if old, ok := held[slot]; ok {
		unix.Close(old)
		delete(held, slot)
	}
	switch fields[0] {
	case "C":
		return "OK"
	case "O":
		if len(fields) != 4 {
			return "ERR malformed open request"
		}
		fd, err := openTapQueue(fields[2], fields[3], offload)
		if err != nil {
			return "ERR " + err.Error()
		}
		held[slot] = fd

		return fmt.Sprintf("OK %d", fd)
	default:
		return "ERR unknown request"
	}
}

// openTapQueue opens and configures a queue of tap name in the netns at nsPath as Firecracker does. tun keeps the
// netns of the opener, hence the setns on this locked thread, which then stays in the last netns entered.
func openTapQueue(nsPath, name string, offload int) (int, error) {
	nsFD, err := unix.Open(nsPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open netns %s: %w", nsPath, err)
	}
	err = unix.Setns(nsFD, unix.CLONE_NEWNET)
	unix.Close(nsFD)
	if err != nil {
		return -1, fmt.Errorf("setns %s: %w", nsPath, err)
	}
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open /dev/net/tun: %w", err)
	}
	ifr, err := unix.NewIfreq(name)
	if err == nil {
		ifr.SetUint16(tapQueueFlags)
		err = unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr)
	}
	if err == nil {
		err = unix.IoctlSetPointerInt(fd, unix.TUNSETVNETHDRSZ, tapVnetHdrSize)
	}
	if err == nil {
		err = unix.IoctlSetInt(fd, unix.TUNSETOFFLOAD, offload)
	}
	if err != nil {
		unix.Close(fd)

		return -1, fmt.Errorf("configure tap queue %s: %w", name, err)
	}

	return fd, nil
}
