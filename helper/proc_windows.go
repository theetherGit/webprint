//go:build windows

package main

import (
	"bufio"
	"os/exec"
	"syscall"
)

// detach starts the helper without a console window of its own.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

// hideWindow hides the console window Windows opens for a program started at login.
func hideWindow() {
	console, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
	if console != 0 {
		syscall.NewLazyDLL("user32.dll").NewProc("ShowWindow").Call(console, 0) // SW_HIDE
	}
}

// askSecret reads a line. On Windows the password is shown as it is typed.
func askSecret(in *bufio.Reader, prompt string) string {
	return ask(in, prompt+"(shown as you type) ")
}
