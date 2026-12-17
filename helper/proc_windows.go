//go:build windows

package main

import (
	"bufio"
	"os"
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

// replaceProgram puts a new program in an old one's place. Windows does not
// let a running program be overwritten, but does let it be renamed; the next
// start deletes the old one.
func replaceProgram(fresh, self string) error {
	old := self + ".old"
	os.Remove(old)
	if err := os.Rename(self, old); err != nil {
		return err
	}
	if err := os.Rename(fresh, self); err != nil {
		os.Rename(old, self)
		return err
	}
	return nil
}

// deleteProgram deletes this running program: it is renamed, and deleted a
// moment after it has ended.
func deleteProgram(self string) error {
	old := self + ".old"
	os.Remove(old)
	if err := os.Rename(self, old); err != nil {
		return err
	}
	cmd := exec.Command("cmd")
	detach(cmd)
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr.CmdLine = `cmd /d /c ping -n 4 127.0.0.1 >nul & del /f /q "` + old + `"`
	return cmd.Start()
}
