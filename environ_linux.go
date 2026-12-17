package main

import "syscall"

// hideEnviron keeps other processes of the same user, such as LibreOffice
// while it reads an uploaded document, from reading the passwords out of
// /proc/<pid>/environ. Programs we start are not affected.
func hideEnviron() {
	const prSetDumpable = 4
	syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0)
}
