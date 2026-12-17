package main

// The parts that differ by operating system: adding the printer, starting at
// login, and telling the person when a job did not go through. Tested on
// Linux; the macOS and Windows branches follow those systems' documented
// commands but have not been run.

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func localName(p remotePrinter) string { return "Webprint_" + p.Name }

func printerURI(port int, p remotePrinter) string {
	return "ipp://127.0.0.1:" + strconv.Itoa(port) + "/printers/" + p.Name
}

func command(timeout time.Duration, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	done := make(chan struct{})
	var out []byte
	var err error
	go func() { out, err = cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
		<-done
		return "", errors.New(name + " took too long")
	}
	text := strings.TrimSpace(string(out))
	if err != nil && text != "" {
		err = errors.New(text)
	}
	return text, err
}

// lpadminArgs adds the helper as a driverless printer. A job the server turns
// down is dropped with its reason, instead of pausing the printer to retry.
func lpadminArgs(port int, p remotePrinter) []string {
	return []string{"-p", localName(p), "-E", "-v", printerURI(port, p), "-m", "everywhere",
		"-D", pretty(p.Name) + " (Webprint)", "-o", "printer-error-policy=abort-job"}
}

func addPrinter(port int, p remotePrinter) error {
	if runtime.GOOS == "windows" {
		_, err := command(90*time.Second, "powershell", "-NoProfile", "-Command",
			"Add-Printer -IppURL 'http://127.0.0.1:"+strconv.Itoa(port)+"/printers/"+p.Name+"'")
		return err
	}
	if _, err := command(60*time.Second, "lpadmin", lpadminArgs(port, p)...); err != nil {
		return err
	}
	if p.duplex() { // start two-sided, as the web page does; only takes effect once the printer exists
		command(30*time.Second, "lpadmin", "-p", localName(p), "-o", "Duplex=DuplexNoTumble")
	}
	return nil
}

func addPrinterHint(port int, p remotePrinter) string {
	if runtime.GOOS == "windows" {
		return "in PowerShell: Add-Printer -IppURL 'http://127.0.0.1:" + strconv.Itoa(port) + "/printers/" + p.Name + "'"
	}
	args := lpadminArgs(port, p)
	for i, a := range args {
		if strings.ContainsAny(a, " ()") {
			args[i] = "'" + a + "'"
		}
	}
	return "sudo lpadmin " + strings.Join(args, " ") + "   (with \"webprint-helper run\" running)"
}

// localPrinters lists this computer's printers that point at the helper.
func localPrinters(port int) []string {
	mark := "127.0.0.1:" + strconv.Itoa(port) + "/printers/"
	var names []string
	if runtime.GOOS == "windows" {
		out, _ := command(30*time.Second, "powershell", "-NoProfile", "-Command",
			"Get-Printer | Where-Object { $_.PortName -like '*"+mark+"*' } | ForEach-Object { $_.Name }")
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				names = append(names, line)
			}
		}
		return names
	}
	out, _ := command(15*time.Second, "lpstat", "-v")
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() { // "device for Webprint_X: ipp://127.0.0.1:6310/printers/X"
		line := sc.Text()
		if before, after, ok := strings.Cut(line, ": "); ok && strings.Contains(after, mark) {
			fields := strings.Fields(before)
			names = append(names, fields[len(fields)-1])
		}
	}
	return names
}

func removePrinter(port int, name string) error {
	if runtime.GOOS == "windows" {
		_, err := command(30*time.Second, "powershell", "-NoProfile", "-Command", "Remove-Printer -Name '"+strings.ReplaceAll(name, "'", "''")+"'")
		return err
	}
	_, err := command(30*time.Second, "lpadmin", "-x", name)
	return err
}

const (
	unitName  = "webprint-helper.service"
	agentName = "webprint.helper"
	runKey    = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
)

// autostart makes the helper start when the person signs in (and starts or
// restarts it now), or undoes that.
func autostart(on bool) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "linux":
		unit := filepath.Join(home, ".config", "systemd", "user", unitName)
		desktop := filepath.Join(home, ".config", "autostart", "webprint-helper.desktop")
		if !on {
			command(15*time.Second, "systemctl", "--user", "disable", "--now", unitName)
			os.Remove(unit)
			os.Remove(desktop)
			command(15*time.Second, "systemctl", "--user", "daemon-reload")
			stopDetached()
			return nil
		}
		os.MkdirAll(filepath.Dir(unit), 0o755)
		text := "[Unit]\nDescription=Webprint helper: a local printer that passes jobs to the print server\n\n" +
			"[Service]\nExecStart=\"" + self + "\" run\nRestart=on-failure\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n"
		if err := os.WriteFile(unit, []byte(text), 0o644); err != nil {
			return err
		}
		command(15*time.Second, "systemctl", "--user", "daemon-reload")
		if _, err := command(20*time.Second, "systemctl", "--user", "enable", unitName); err == nil {
			if _, err = command(20*time.Second, "systemctl", "--user", "restart", unitName); err == nil {
				return nil
			}
			command(15*time.Second, "systemctl", "--user", "disable", unitName)
		}
		// no systemd for this user: the desktop's own autostart list, and start it now
		os.Remove(unit)
		os.MkdirAll(filepath.Dir(desktop), 0o755)
		entry := "[Desktop Entry]\nType=Application\nName=Webprint helper\nExec=\"" + self + "\" run -background\nX-GNOME-Autostart-enabled=true\n"
		if err := os.WriteFile(desktop, []byte(entry), 0o644); err != nil {
			return err
		}
		stopDetached()
		return startDetached(self)
	case "darwin":
		plist := filepath.Join(home, "Library", "LaunchAgents", agentName+".plist")
		command(15*time.Second, "launchctl", "unload", plist)
		if !on {
			os.Remove(plist)
			return nil
		}
		os.MkdirAll(filepath.Dir(plist), 0o755)
		text := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>` + agentName + `</string>
  <key>ProgramArguments</key><array><string>` + xmlText(self) + `</string><string>run</string><string>-background</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
</dict></plist>
`
		if err := os.WriteFile(plist, []byte(text), 0o644); err != nil {
			return err
		}
		_, err := command(20*time.Second, "launchctl", "load", "-w", plist)
		return err
	case "windows":
		stopDetached()
		if !on {
			command(15*time.Second, "reg", "delete", runKey, "/v", "WebprintHelper", "/f")
			return nil
		}
		if _, err := command(15*time.Second, "reg", "add", runKey, "/v", "WebprintHelper", "/t", "REG_SZ",
			"/d", `"`+self+`" run -background`, "/f"); err != nil {
			return err
		}
		return startDetached(self)
	}
	return fmt.Errorf("starting at login is not set up for %s; run \"webprint-helper run\" yourself", runtime.GOOS)
}

func xmlText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func pidPath() string { return filepath.Join(configDir(), "helper.pid") }

// startDetached runs the helper in the background, outliving this command.
func startDetached(self string) error {
	cmd := exec.Command(self, "run", "-background")
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	os.WriteFile(pidPath(), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	return cmd.Process.Release()
}

// stopDetached stops the background helper. The process number in the file may
// be left from before a restart of the computer and belong to something else by
// now, so it counts only if a helper answers and does not name another number.
func stopDetached() {
	data, err := os.ReadFile(pidPath())
	if err != nil {
		return
	}
	os.Remove(pidPath())
	cfg, _ := loadConfig()
	running, answered := helperInfo(cfg.Port)
	if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 && running && (answered == 0 || answered == pid) {
		if p, err := os.FindProcess(pid); err == nil {
			p.Kill()
			time.Sleep(300 * time.Millisecond)
		}
	}
}

// notify shows a desktop message, where the system has a simple way to.
func notify(title, text string) {
	switch runtime.GOOS {
	case "linux":
		exec.Command("notify-send", "--app-name=Webprint", title, text).Start()
	case "darwin":
		quote := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
		exec.Command("osascript", "-e", "display notification "+quote(text)+" with title "+quote(title)).Start()
	}
}
