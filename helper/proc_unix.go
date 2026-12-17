//go:build !windows

package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// detach lets a started helper keep running after this command ends.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func hideWindow() {}

// askSecret reads a line without showing it, when typed at a terminal.
func askSecret(in *bufio.Reader, prompt string) string {
	st, err := os.Stdin.Stat()
	terminal := err == nil && st.Mode()&os.ModeCharDevice != 0
	if terminal {
		off := exec.Command("stty", "-echo")
		off.Stdin = os.Stdin
		if off.Run() == nil {
			defer func() {
				on := exec.Command("stty", "echo")
				on.Stdin = os.Stdin
				on.Run()
				fmt.Println()
			}()
		}
	}
	return ask(in, prompt)
}
