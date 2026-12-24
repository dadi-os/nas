//go:build linux

package main

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// asFSUser runs fn on a dedicated OS thread whose supplementary groups are groups and whose
// filesystem uid and gid are uid and gid, so the kernel checks permissions (group box
// included) and owns everything fn creates as that user instead of root. The thread stays
// locked and exits with the goroutine, so the switched identity never reaches other work. A
// panic in fn is raised again in the caller.
func asFSUser(uid, gid int, groups []int, fn func()) error {
	type outcome struct {
		err   error
		panic any
	}
	done := make(chan outcome, 1)
	go func() {
		runtime.LockOSThread()
		if err := setThreadGroups(groups); err != nil {
			done <- outcome{err: err}
			return
		}
		if err := setFSID(syscall.SYS_SETFSGID, gid); err != nil {
			done <- outcome{err: err}
			return
		}
		if err := setFSID(syscall.SYS_SETFSUID, uid); err != nil {
			done <- outcome{err: err}
			return
		}
		defer func() {
			if p := recover(); p != nil {
				done <- outcome{panic: p}
			}
		}()
		fn()
		done <- outcome{}
	}()
	o := <-done
	if o.panic != nil {
		panic(o.panic)
	}
	return o.err
}

// setFSID calls setfsuid or setfsgid (trap) for id. Neither reports failure, only the
// previous id, so a second call with -1 reads the current id back to confirm the switch.
func setFSID(trap uintptr, id int) error {
	syscall.RawSyscall(trap, uintptr(id), 0, 0)
	current, _, _ := syscall.RawSyscall(trap, ^uintptr(0), 0, 0)
	if int(uint32(current)) != id {
		return fmt.Errorf("switch filesystem id to %d: still %d", id, int(uint32(current)))
	}
	return nil
}

// setThreadGroups sets the calling thread's supplementary groups with the raw setgroups
// system call, which (unlike syscall.Setgroups) changes this thread alone.
func setThreadGroups(groups []int) error {
	gids := make([]uint32, len(groups))
	for i, g := range groups {
		gids[i] = uint32(g)
	}
	var p unsafe.Pointer
	if len(gids) > 0 {
		p = unsafe.Pointer(&gids[0])
	}
	if _, _, errno := syscall.RawSyscall(syscall.SYS_SETGROUPS, uintptr(len(gids)), uintptr(p), 0); errno != 0 {
		return fmt.Errorf("set thread groups %v: %w", groups, errno)
	}
	return nil
}
