//go:build linux

package worker

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// procRoot is the /proc directory service mode reads.
const procRoot = "/proc"

// listenerOwnedBy decides whether the TCP listeners on port (IPv4 and IPv6,
// any local address) all belong to the process rootPID or its descendants,
// from this host's /proc (checkListenerOwnership).
func listenerOwnedBy(rootPID, port int) (listenerVerdict, error) {
	return checkListenerOwnership(dirProcSource(procRoot), rootPID, port)
}

// readProcStat reads and parses /proc/<pid>/stat.
func readProcStat(pid int) (procStat, error) {
	return dirProcSource(procRoot).stat(pid)
}

// procFDStat returns the FileInfo of the file open as descriptor fd of
// process pid (os.Stat of /proc/<pid>/fd/<fd>, which resolves to that file).
func procFDStat(pid, fd int) (os.FileInfo, error) {
	return os.Stat(filepath.Join(procRoot, strconv.Itoa(pid), "fd", strconv.Itoa(fd)))
}

// groupLeftoverWait bounds how long killGroupLeftovers waits for the
// processes it sent SIGKILL to be gone.
const groupLeftoverWait = 2 * time.Second

// killGroupLeftovers ends what is left of process group pgid once its leader
// (pid = pgid, start time startTime) is gone. A launched service's group is
// SIGKILLed by toolexec after its leader was reaped; a service taken up after
// a restart has no such parent, so this does it:
//
//   - a process with pid = pgid and another start time is a newer process,
//     so a group pgid is another one: nothing is done; nor when that /proc
//     entry cannot be read for another reason than its absence;
//   - otherwise (no process with pid = pgid, or the leader itself, e.g. a
//     zombie) the processes whose process group is pgid are the old group's
//     leftovers (Linux does not reuse a pid while it is the id of a process
//     group that still has members): when there is any that is neither a
//     zombie nor dead, -pgid gets SIGKILL and it waits up to
//     groupLeftoverWait until none is left.
//
// It reports whether SIGKILL was sent and whether such processes were still
// there when the wait ended.
func killGroupLeftovers(pgid int, startTime uint64) (killed, left bool) {
	if pgid <= 1 {
		return false, false
	}
	src := dirProcSource(procRoot)
	switch ps, err := src.stat(pgid); {
	case err == nil && ps.startTime != startTime:
		return false, false // another, newer process group
	case err != nil && !procGone(err):
		return false, false // the leader cannot be told: never signal on a guess
	}
	members := func() bool {
		pids, err := src.pids()
		if err != nil {
			return false
		}
		for _, pid := range pids {
			ps, err := src.stat(pid)
			if err == nil && ps.pgrp == pgid && ps.state != "Z" && ps.state != "X" {
				return true
			}
		}
		return false
	}
	if !members() {
		return false, false
	}
	killed = syscall.Kill(-pgid, syscall.SIGKILL) == nil
	deadline := time.Now().Add(groupLeftoverWait)
	for members() {
		if time.Now().After(deadline) {
			return killed, true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return killed, false
}
