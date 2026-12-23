package voice

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

const supported = true

// startTied starts cmd so that it dies with the daemon, also when that is
// killed: a leftover device would stay the default and record silence. The
// signal is tied to the thread that started the process, so that thread is
// kept for as long as the calling goroutine lives.
func startTied(cmd *exec.Cmd) error {
	runtime.LockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd.Start()
}

// shrinkPipe brings a pipe from 64 KB, over a second of audio, to one page.
func shrinkPipe(f *os.File) {
	const setPipeSize = 1031 // F_SETPIPE_SZ
	if c, err := f.SyscallConn(); err == nil {
		c.Control(func(fd uintptr) { syscall.Syscall(syscall.SYS_FCNTL, fd, setPipeSize, 4096) })
	}
}
