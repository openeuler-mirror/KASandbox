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

// tapKeeperMain handles the `--tap-keeper` sub-mode: it stays up and holds the
// TAP queues of the network slots.
//
// When Firecracker exits, the kernel closes its TAP file and tun_detach waits
// for an RCU expedited grace period inside the global rtnl lock, so when a
// hundred sandboxes pause at once these exits can only complete one by one; the
// link goes down with them, and the link watch thread later handles each one
// under rtnl as well. With the queues held by this process, a Firecracker exit
// only drops its own reference, the queue stays attached to the device, and the
// next Firecracker duplicates the same queue and carries on with it.
//
// The orchestrator sends requests over a SOCK_SEQPACKET connection on fd 3, and
// each request gets one reply:
//
//	O <slot> <netns path> <tap name>  enter that netns, open and configure a TAP
//	                                  queue, reply "OK <fd>"; fd is the
//	                                  descriptor number in this process, which
//	                                  the orchestrator copies with pidfd_getfd;
//	C <slot>                          close the queue held for the slot, reply "OK".
//	R                                 (with SCM_RIGHTS) hold the passed sockets and close
//	                                  them after passedFDCloseDelay, reply "OK".
//
// On error the reply is "ERR <reason>". When the connection closes (the
// orchestrator exits), this process exits, closing the queues it holds.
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

// maxPassedFDs bounds the descriptors accepted with one "R" request.
const maxPassedFDs = 8

// passedFDCloseDelay is how long the keeper holds a socket passed with "R".
// Firecracker is forked straight from the orchestrator, so a start forked
// while the orchestrator still has the socket open copies it and closes the
// copy when it execs. Holding the socket past every such fork-to-exec window
// makes the keeper's close the last one, so the release (for a netfilter
// socket, nf_tables flushing its destroy work behind an RCU grace period)
// never runs in a Firecracker start. The keeper itself never forks.
const passedFDCloseDelay = time.Second

// passedFDs returns the descriptors carried in SCM_RIGHTS control messages.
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

// closeLater closes fds after delay without blocking the request loop: the
// close of a netfilter socket can wait seconds for an RCU grace period.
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

// openTapQueue opens a queue of the TAP device name in the netns at nsPath and
// configures it the way Firecracker does. tun records the current netns when
// /dev/net/tun is opened, so it setns first (main has called LockOSThread; the
// thread then stays in the last netns it entered, which does not affect queues
// already open).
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
