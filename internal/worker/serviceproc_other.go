//go:build !linux

package worker

import (
	"errors"
	"os"
)

// errProcUnsupported is returned where service mode needs Linux /proc.
// Service mode is refused at start-up on other systems; these stubs make
// every check fail closed.
var errProcUnsupported = errors.New("cannot verify which process holds the port: this needs Linux /proc (service mode runs on Linux only)")

// listenerOwnedBy cannot verify anything here: never owned.
func listenerOwnedBy(rootPID, port int) (listenerVerdict, error) {
	return 0, errProcUnsupported
}

// readProcStat cannot read process information here.
func readProcStat(pid int) (procStat, error) {
	return procStat{}, errProcUnsupported
}

// procFDStat cannot read process information here.
func procFDStat(pid, fd int) (os.FileInfo, error) {
	return nil, errProcUnsupported
}

// killGroupLeftovers cannot find a process group's members here: it signals
// nothing.
func killGroupLeftovers(pgid int, startTime uint64) (killed, left bool) {
	return false, false
}
