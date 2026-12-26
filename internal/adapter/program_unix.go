//go:build unix

package adapter

import (
	"os"
	"strconv"
	"syscall"
)

const programsSupported = true

var signalNames = map[syscall.Signal]string{
	syscall.SIGHUP: "SIGHUP", syscall.SIGINT: "SIGINT", syscall.SIGQUIT: "SIGQUIT", syscall.SIGILL: "SIGILL",
	syscall.SIGTRAP: "SIGTRAP", syscall.SIGABRT: "SIGABRT", syscall.SIGBUS: "SIGBUS", syscall.SIGFPE: "SIGFPE",
	syscall.SIGKILL: "SIGKILL", syscall.SIGUSR1: "SIGUSR1", syscall.SIGSEGV: "SIGSEGV", syscall.SIGUSR2: "SIGUSR2",
	syscall.SIGPIPE: "SIGPIPE", syscall.SIGALRM: "SIGALRM", syscall.SIGTERM: "SIGTERM", syscall.SIGXCPU: "SIGXCPU",
	syscall.SIGXFSZ: "SIGXFSZ", syscall.SIGSYS: "SIGSYS",
}

// exitStatus says how a failed program ended, as status=N or signal=NAME. A
// signal without a name here keeps its number.
func exitStatus(s *os.ProcessState) string {
	if s != nil {
		if w, ok := s.Sys().(syscall.WaitStatus); ok && w.Signaled() {
			name := signalNames[w.Signal()]
			if name == "" {
				name = strconv.Itoa(int(w.Signal()))
			}
			return "signal=" + name
		}
	}
	return "status=" + strconv.Itoa(s.ExitCode())
}
