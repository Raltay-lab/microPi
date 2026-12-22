//go:build darwin

package tools

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// µPi: zero-dependency pure-Go Darwin PTY allocation using /dev/ptmx and TIOCPTYGNAME.
func startPTYCommand(cmd *exec.Cmd, cols, rows uint16) (*os.File, error) {
	// Open non-blocking so Go's netpoller manages the master FD and Close() immediately wakes readLoop(),
	// even if a background descendant still holds the slave PTY open.
	masterFD, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	master := os.NewFile(uintptr(masterFD), "/dev/ptmx")

	if err := unix.IoctlSetInt(masterFD, unix.TIOCPTYGRANT, 0); err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("grant pty: %w", err)
	}
	if err := unix.IoctlSetInt(masterFD, unix.TIOCPTYUNLK, 0); err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("unlock pty: %w", err)
	}
	var nameBuf [128]byte
	//nolint:gosec // G103: TIOCPTYGNAME writes a null-terminated slave pts path into the fixed 128-byte buffer.
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(masterFD), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&nameBuf[0])))
	if errno != 0 {
		_ = master.Close()
		return nil, fmt.Errorf("get pty name: %w", errno)
	}
	n := bytes.IndexByte(nameBuf[:], 0)
	if n < 0 {
		n = len(nameBuf)
	}
	slavePath := string(nameBuf[:n])

	slaveFD, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("open %s: %w", slavePath, err)
	}
	slave := os.NewFile(uintptr(slaveFD), slavePath)

	ws := &unix.Winsize{Row: rows, Col: cols}
	if err := unix.IoctlSetWinsize(slaveFD, unix.TIOCSWINSZ, ws); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return nil, fmt.Errorf("set pty winsize: %w", err)
	}

	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return nil, err
	}
	_ = slave.Close()
	return master, nil
}
