// webprint-helper makes a Webprint server show up as a printer on this
// computer. It runs in the background, listens only on this computer, and
// passes every job from the system's print dialog to the server over the
// same /print the web page uses. Nothing changes on the server.
//
//	webprint-helper setup    ask for the server address and your password, add the printer
//	webprint-helper run      run the helper (what starting at login does)
//	webprint-helper status   show what is set up and whether it is working
//	webprint-helper restart  start the helper again, for example after replacing the program
//	webprint-helper update   replace the program with the newest release
//	webprint-helper remove   take the printers, the settings and the program itself away again
//
// Standard library only. Build: go build -o webprint-helper ./helper
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const defaultPort = 6310

// version is filled in when a release is built.
var version = "dev"

type config struct {
	Server   string          `json:"server"`
	Password string          `json:"password"`
	User     string          `json:"user"`     // who the server says that password belongs to
	Port     int             `json:"port"`     // where the local printer listens, on this computer only
	Printers []remotePrinter `json:"printers"` // as last seen, so the helper can answer while offline
}

// configDir is where the helper keeps its settings and log.
func configDir() string {
	if d := os.Getenv("WEBPRINT_HELPER_DIR"); d != "" {
		return d
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	return filepath.Join(base, "webprint-helper")
}

func configPath() string { return filepath.Join(configDir(), "config.json") }

func loadConfig() (config, error) {
	var c config
	data, err := os.ReadFile(configPath())
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(data, &c)
	if c.Port == 0 {
		c.Port = defaultPort
	}
	return c, err
}

// saveConfig writes the settings so that only this user can read them: the
// file holds the print password.
func saveConfig(c config) error {
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}

func main() {
	log.SetFlags(log.LstdFlags)
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "setup":
		os.Exit(setup(os.Args[2:]))
	case "run":
		os.Exit(run(os.Args[2:]))
	case "status":
		os.Exit(status())
	case "update":
		os.Exit(update())
	case "remove":
		os.Exit(remove())
	case "restart":
		os.Exit(restart())
	case "version", "-version", "--version":
		fmt.Println("webprint-helper", version)
	default:
		fmt.Fprint(os.Stderr, `webprint-helper: makes a Webprint server show up as a printer on this computer

  webprint-helper setup    ask for the server address and your password, then add the printer
  webprint-helper run      run the helper (starting at login does this for you)
  webprint-helper status   show what is set up and whether it is working
  webprint-helper restart  start the helper again, for example after replacing the program
  webprint-helper update   replace the program with the newest release, keeping your settings
  webprint-helper remove   take the printers, the settings and the program itself away again
  webprint-helper version  show which version this is
`)
		os.Exit(2)
	}
}

// listen opens the local printer's port on this computer only. The printers
// are added with 127.0.0.1 as their address, so having that one is a must: if
// another account's program holds it, documents would go there instead.
func listen(port int) ([]net.Listener, error) {
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	list := []net.Listener{l}
	if l, err := net.Listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
		list = append(list, l)
	}
	return list, nil
}

func (h *helper) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /printers/{name}", h.serveIPP)
	mux.HandleFunc("POST /printers/{name}/{job}", h.serveIPP)
	mux.HandleFunc("POST /ipp/print", h.serveIPP)
	// how the other commands tell that the helper is running, and as which
	// process. Every account on this computer can read it.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) || r.Header.Get("Origin") != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"helper": "webprint", "version": version, "pid": os.Getpid()})
	})
	return mux
}

// serve starts answering on the listeners and returns a function that stops.
func (h *helper) serve(listeners []net.Listener) func() {
	srv := &http.Server{Handler: h.routes(), ReadHeaderTimeout: 15 * time.Second}
	for _, l := range listeners {
		go srv.Serve(l)
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
		os.RemoveAll(h.spool)
	}
}

func run(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	background := fs.Bool("background", false, "started at login: log to a file and show no window")
	fs.Parse(args)
	if *background {
		hideWindow()
		if f, err := openLog(); err == nil {
			log.SetOutput(f)
		}
	}
	cfg, err := loadConfig()
	if err != nil || cfg.Server == "" {
		fmt.Fprintln(os.Stderr, "Not set up yet. Run: webprint-helper setup")
		return 1
	}
	listeners, err := listen(cfg.Port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Port %d on this computer is in use (is the helper already running?): %v\n", cfg.Port, err)
		return 1
	}
	h, err := newHelper(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *background { // however it was started, "restart" and "remove" can find it
		os.WriteFile(pidPath(), []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if self, err := program(); err == nil {
		os.Remove(self + ".old") // what an update on Windows leaves behind
	}
	stop := h.serve(listeners)
	log.Printf("webprint-helper: local printer on port %d of this computer only, passing jobs to %s", cfg.Port, cfg.Server)
	go func() {
		for {
			h.refresh()
			time.Sleep(30 * time.Second)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	stop()
	return 0
}

// openLog returns the background log, started afresh once it has grown large.
func openLog() (*os.File, error) {
	path := filepath.Join(configDir(), "helper.log")
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// normalizeServer tidies what someone typed as the server address.
func normalizeServer(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("no address given")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("that is not a web address")
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

// signIn checks a password with the server and returns whose it is.
func signIn(server, password string) (user string, status int, message string, err error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.PostForm(server+"/api/login", url.Values{"password": {password}, "remember": {"off"}})
	if err != nil {
		return "", 0, "", err
	}
	defer resp.Body.Close()
	var body struct {
		User  string `json:"user"`
		Error string `json:"error"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body)
	return body.User, resp.StatusCode, body.Error, nil
}

func ask(in *bufio.Reader, prompt string) string {
	fmt.Print(prompt)
	line, _ := in.ReadString('\n')
	return strings.TrimSpace(line)
}

func setup(args []string) int {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	server := fs.String("server", "", "address of the print server, such as https://print.example.com")
	port := fs.Int("port", 0, "port for the local printer on this computer (default 6310)")
	noPrinter := fs.Bool("no-printer", false, "do not add the printer to the system")
	noStart := fs.Bool("no-autostart", false, "do not start the helper at login")
	fs.Parse(args)
	in := bufio.NewReader(os.Stdin)
	cfg, _ := loadConfig()
	if *port != 0 {
		cfg.Port = *port
	}
	if cfg.Port == 0 {
		cfg.Port = defaultPort
	}

	// 1. the server
	for {
		given := *server
		if given == "" {
			hint := ""
			if cfg.Server != "" {
				hint = " [" + cfg.Server + "]"
			}
			if given = ask(in, "Print server address"+hint+": "); given == "" {
				given = cfg.Server
			}
		}
		addr, err := normalizeServer(given)
		if err == nil {
			var list []remotePrinter
			if list, err = fetchPrinters(addr); err == nil {
				cfg.Server, cfg.Printers = addr, list
				break
			}
			if !strings.Contains(given, "://") { // https was assumed; say how to ask for plain http
				err = errors.New("no https server answers at " + strings.TrimPrefix(addr, "https://") +
					". If it is a plain http address on your own network, type it with http:// in front")
			}
		}
		fmt.Println("  That did not work:", plain(err))
		if *server != "" {
			return 1
		}
	}
	if u, _ := url.Parse(cfg.Server); u != nil && u.Scheme == "http" && !loopbackHost(u.Host) {
		fmt.Println("  Note: this address is not https, so your password and documents travel unencrypted. Fine on a home network, not across the internet.")
	}

	// 2. the password
	for tries := 0; ; tries++ {
		password := os.Getenv("WEBPRINT_PASSWORD")
		fromEnv := password != ""
		if !fromEnv {
			password = askSecret(in, "Your print password: ")
		}
		user, code, message, err := signIn(cfg.Server, password)
		if err == nil && code == http.StatusOK {
			cfg.Password, cfg.User = password, user
			if user != "" {
				fmt.Println("  Signed in as", user+".")
			} else {
				fmt.Println("  Password accepted.")
			}
			break
		}
		if err != nil {
			message = plain(err)
		} else if message == "" {
			message = "the server answered HTTP " + strconv.Itoa(code)
		}
		fmt.Println("  That did not work:", message)
		if fromEnv || tries >= 2 || code == http.StatusTooManyRequests {
			return 1 // stop before the server locks this address out
		}
	}
	if err := saveConfig(cfg); err != nil {
		fmt.Println("Could not save the settings:", err)
		return 1
	}
	fmt.Println("  Settings saved in", configPath(), "(readable by you only).")

	// 3. start at login, and now
	started := false
	if !*noStart {
		if err := autostart(true); err != nil {
			fmt.Println("  Could not set the helper to start at login:", err)
		} else {
			fmt.Println("  The helper will start when you sign in.")
		}
		started = waitForHelper(cfg.Port, 6*time.Second)
	}

	// 4. the printer. Adding it asks the helper what the printer can do, so
	// something has to answer on the port while that happens.
	if !*noPrinter {
		var stop func()
		if !started && !helperAnswers(cfg.Port) {
			if listeners, err := listen(cfg.Port); err == nil {
				if h, err := newHelper(cfg); err == nil {
					stop = h.serve(listeners)
				}
			}
		}
		for _, p := range cfg.Printers {
			if err := addPrinter(cfg.Port, p); err != nil {
				fmt.Printf("  Could not add %q to this computer's printers: %v\n", pretty(p.Name), err)
				fmt.Println("  To add it by hand:", addPrinterHint(cfg.Port, p))
			} else {
				fmt.Printf("  Added the printer %q.\n", localName(p))
			}
		}
		if stop != nil {
			stop()
		}
	}
	if !started {
		fmt.Println("\nThe helper is not running yet. Start it with:  webprint-helper run")
	} else {
		fmt.Println("\nDone. Print from any app and choose the Webprint printer.")
	}
	return 0
}

func helperAnswers(port int) bool {
	ok, _ := helperInfo(port)
	return ok
}

// helperInfo asks whether a helper is running on a port, and as which process
// (0 if it is too old to say).
func helperInfo(port int) (running bool, pid int) {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/")
	if err != nil {
		return false, 0
	}
	defer resp.Body.Close()
	var body struct {
		Helper string `json:"helper"`
		PID    int    `json:"pid"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body)
	return body.Helper == "webprint", body.PID
}

func waitForHelper(port int, limit time.Duration) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		if helperAnswers(port) {
			return true
		}
	}
	return false
}

func status() int {
	cfg, err := loadConfig()
	if err != nil || cfg.Server == "" {
		fmt.Println("Not set up yet. Run: webprint-helper setup")
		return 1
	}
	fmt.Println("Print server:  ", cfg.Server)
	if cfg.User != "" {
		fmt.Println("Signed in as:  ", cfg.User)
	}
	ok := true
	if list, err := fetchPrinters(cfg.Server); err != nil {
		fmt.Println("Server:         NOT reachable:", plain(err))
		ok = false
	} else {
		fmt.Printf("Server:         reachable, %d printer(s)\n", len(list))
		for _, p := range list {
			fmt.Printf("                  %s: %s\n", pretty(p.Name), p.Status)
		}
	}
	if helperAnswers(cfg.Port) {
		fmt.Printf("Helper:         running (port %d on this computer)\n", cfg.Port)
	} else {
		fmt.Println("Helper:         NOT running. Start it with: webprint-helper run")
		ok = false
	}
	fmt.Println("Local printers:", strings.Join(localPrinters(cfg.Port), ", "))
	if !ok {
		return 1
	}
	return 0
}

// restart starts the background helper afresh, keeping its settings. An
// installer runs this after putting a newer program in place.
func restart() int {
	cfg, err := loadConfig()
	if err != nil || cfg.Server == "" {
		fmt.Println("Not set up yet. Run: webprint-helper setup")
		return 1
	}
	if err := autostart(true); err != nil {
		fmt.Println("Could not restart the helper in the background:", err)
		fmt.Println("Start it yourself with: webprint-helper run")
		return 1
	}
	if !waitForHelper(cfg.Port, 8*time.Second) {
		fmt.Println("The helper was started but is not answering yet. Check with: webprint-helper status")
		return 1
	}
	fmt.Println("The helper is running (" + version + ").")
	return 0
}

// remove takes everything the helper put on this computer away again, the
// program itself last.
func remove() int {
	cfg, _ := loadConfig()
	if cfg.Port == 0 {
		cfg.Port = defaultPort
	}
	for _, name := range localPrinters(cfg.Port) {
		if err := removePrinter(cfg.Port, name); err != nil {
			fmt.Printf("Could not remove the printer %q: %v\n", name, err)
			if runtime.GOOS != "windows" && safeName.MatchString(name) {
				fmt.Println("  To remove it by hand: sudo lpadmin -x", name)
			}
		} else {
			fmt.Printf("Removed the printer %q.\n", name)
		}
	}
	if err := autostart(false); err != nil {
		fmt.Println("Could not turn off starting at login:", err)
	}
	if err := os.RemoveAll(configDir()); err != nil {
		fmt.Println("Could not delete the settings:", err)
		return 1
	}
	fmt.Println("The helper's settings, including the saved password, are deleted.")
	self, err := program()
	if err == nil {
		err = deleteProgram(self)
	}
	if err != nil {
		fmt.Println("Could not delete the program itself:", err)
		return 1
	}
	fmt.Println("The program is deleted:", self)
	return 0
}
