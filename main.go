// Webprint - Go version of the Flask print service.
// Standard library only; Linux/macOS (it drives the CUPS command line tools).
// Build: go build -ldflags="-s -w" -o webprint .
//
// Needs on PATH: lp, lpstat, lpoptions (cups-client) and soffice (LibreOffice).
// To count pages (needed for MAX_SHEETS) and draw the preview: pdfinfo and
// pdftoppm (poppler-utils).
// To cancel jobs: cancel (cups-client). The queue is read from CUPS directly;
// if that fails, lpstat and lpq (cups-bsd) are used instead.
//
// Environment:
//   - PRINT_USERS: who may print, as "Name:password,Name:password". Every
//     password must be different. Or PRINT_PASSWORD for a single unnamed user.
//   - LISTEN_ADDR (default 0.0.0.0:40523)
//   - MAX_UPLOAD_MB (default 50), CONVERT_TIMEOUT_S (default 120)
//   - MAX_SHEETS: most sheets of paper one job may use (default 100, 0 = no limit)
//   - AUDIT_LOG: file to append the audit log to; it always goes to stderr too
//   - HISTORY_FILE: where each user's print history is kept; without it the
//     history lives in memory and is lost on restart
//   - SESSION_FILE: where sign-ins are kept; without it a restart signs everyone out
//   - TRUSTED_PROXIES: networks whose X-Forwarded-For header is believed
//     (default "127.0.0.0/8,::1/128")
//
// Health: GET /health answers 200 when CUPS answers too and 503 when it does
// not, and the log says when the connection to CUPS is lost and when it is
// back. "webprint -healthcheck" asks the running server the same question and
// exits 0 or 1, for Docker's HEALTHCHECK.
package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	maxMB = envInt("MAX_UPLOAD_MB", 50)

	// How long LibreOffice may take to turn a .doc/.docx into a PDF.
	convertTimeout = time.Duration(envInt("CONVERT_TIMEOUT_S", 120)) * time.Second
	// /print answers directly if the job finishes within this time; after it,
	// the reply is a job id the page polls. Keeps every response far below
	// proxy timeouts (Cloudflare gives up after roughly 100 s).
	syncWait = 25 * time.Second
	// Finished jobs stay queryable this long.
	jobTTL = time.Hour
	// The most sheets of paper one job may use (0 = no limit).
	maxSheets = envIntMin("MAX_SHEETS", 100, 0)
	// Password throttling: this many wrong passwords from one client within
	// failWindow locks that client out for lockFor.
	maxFails   = 5
	failWindow = 10 * time.Minute
	lockFor    = 10 * time.Minute
	// And this many from everyone together within failWindow turns away all
	// clients that have not signed in before, so spreading guesses over many
	// addresses gains nothing.
	maxFailsAll = 100
	// What CUPS says a printer can do is asked for at most this often.
	capsTTL = 10 * time.Minute
	// A file uploaded for preview is kept this long after it was last used, so
	// printing it needs no second upload. One user may have at most
	// maxUserUploads files on disk, counting those being printed.
	uploadTTL      = 20 * time.Minute
	maxUserUploads = 8
	// How long sending a request may take: the first for anyone, the second
	// once we know who is uploading.
	readTimeout   = 2 * time.Minute
	uploadTimeout = 15 * time.Minute
	// The printer list is asked for without signing in, and costs several
	// processes per printer, so one answer serves everyone for this long.
	statusFresh = 5 * time.Second
	// Where Linux lists attached USB devices (also visible inside Docker).
	usbSysfs = "/sys/bus/usb/devices"

	// Extension -> allowed file signatures (magic bytes)
	magic = map[string][]string{
		".pdf":  {"%PDF"},
		".png":  {"\x89PNG"},
		".jpg":  {"\xff\xd8\xff"},
		".jpeg": {"\xff\xd8\xff"},
		".docx": {"PK\x03\x04"},
		".doc":  {"\xd0\xcf\x11\xe0"},
	}
	paper = []string{"A4", "A3", "A5", "Letter", "Legal"}
	flips = map[string]string{"long": "two-sided-long-edge", "short": "two-sided-short-edge"}

	pagesRe     = regexp.MustCompile(`^\d+(-\d+)?(,\d+(-\d+)?)*$`)
	safeRe      = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	unsafeRe    = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	manualRe    = regexp.MustCompile(`(?i)manual|by-?pass|multi-?purpose|mp-?tray`)
	optLineRe   = regexp.MustCompile(`^([^/:]+)(?:/[^:]*)?:\s*(.*)$`)
	modelRe     = regexp.MustCompile(`printer-make-and-model='([^']*)'`)
	reasonsRe   = regexp.MustCompile(`printer-state-reasons=(\S+)`)
	offlineRe   = regexp.MustCompile(`offline|unreachable|stopped|paused|shutdown`)
	severityRe  = regexp.MustCompile(`-(error|warning|report)$`)
	nonAlnumRe  = regexp.MustCompile(`[^a-z0-9]`)
	pdfPagesRe  = regexp.MustCompile(`(?m)^Pages:\s+(\d+)`)
	queueJobRe  = regexp.MustCompile(`^(\S+)-(\d+)\s+(\S+)\s+(\d+)\s+(.+)$`)
	requestIDRe = regexp.MustCompile(`request id is \S+-(\d+)`)
	typeRe      = regexp.MustCompile(`printer-type=(\d+)`)
	autoTrayRe  = regexp.MustCompile(`(?i)^(auto|default|autoselect|automatic)$`)

	// printer-state-reasons that stop printing, in plain words
	reasonText = map[string]string{
		"media-empty": "out of paper", "media-needed": "needs paper", "media-jam": "paper jam",
		"door-open": "cover open", "cover-open": "cover open", "interlock-open": "cover open",
		"input-tray-missing": "paper tray missing", "output-tray-missing": "output tray missing",
		"output-area-full": "output tray full", "toner-empty": "toner empty",
		"marker-supply-empty": "toner empty", "marker-waste-full": "waste toner box full",
	}

	defaultPorts = map[string]string{"ipp": "631", "ipps": "631", "http": "80",
		"https": "443", "socket": "9100", "lpd": "515"}
)

// Defaults used when the form does not say otherwise
const (
	defaultPaper = "A4"
	defaultTray  = "auto"
)

func envInt(key string, def int) int { return envIntMin(key, def, 1) }

func envIntMin(key string, def, lowest int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil && n >= lowest {
		return n
	}
	return def
}

// ------------------------------------------------------------ subprocess ----
type output struct {
	stdout, stderr string
	code           int
}

var errTimeout = errors.New("command timed out")

// childEnv is the environment for the commands we run. Some of them read
// files people upload, so they must not be handed the passwords.
func childEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, "PRINT_") })
}

// run executes a command with a timeout. A non-zero exit is not an error
// (check output.code); err is set only for a timeout or a failure to start.
func run(timeout time.Duration, name string, args ...string) (output, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var so, se strings.Builder
	cmd.Stdout, cmd.Stderr = &so, &se
	cmd.Env = childEnv(os.Environ())
	// Own process group, killed as a whole on timeout: soffice is a launcher,
	// and killing only the launcher would leave its worker (soffice.bin) running.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second // don't hang on pipes held by stray children
	err := cmd.Run()
	out := output{stdout: so.String(), stderr: se.String()}
	if ctx.Err() == context.DeadlineExceeded {
		return out, errTimeout
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		out.code = exit.ExitCode()
		return out, nil
	}
	return out, err
}

func listPrinters() []string {
	r, err := run(10*time.Second, "lpstat", "-e")
	if err != nil {
		return nil
	}
	return strings.Fields(r.stdout)
}

// ---------------------------------------------------------------- status ----
type reach int

const (
	reachUnknown reach = iota // can't test (dnssd:, loopback, unresolvable)
	reachUp
	reachDown
)

func checkReachable(uri string) reach {
	u, err := url.Parse(uri)
	if err != nil {
		return reachUnknown // e.g. dnssd:// names with escaped spaces
	}
	if u.Scheme == "usb" {
		return usbPresent(u)
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if port == "" {
		port = defaultPorts[u.Scheme]
	}
	if host == "" || port == "" {
		return reachUnknown // dnssd:, etc.
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return reachUnknown // host loopback (e.g. ipp-usb) can't be tested from inside Docker
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 1500*time.Millisecond)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			return reachUnknown // can't resolve (e.g. .local mDNS inside Docker)
		}
		return reachDown
	}
	conn.Close()
	return reachUp
}

// usbPresent reports whether the printer behind a CUPS usb:// device URI
// (usb://Make/Model?serial=...) is attached and powered, by looking for it in
// the kernel's USB device list. A printer that is switched off drops off the bus.
func usbPresent(u *url.URL) reach {
	entries, err := os.ReadDir(usbSysfs)
	if err != nil {
		return reachUnknown // not Linux, or sysfs is hidden
	}
	norm := func(s string) string { return nonAlnumRe.ReplaceAllString(strings.ToLower(s), "") }
	overlap := func(a, b string) bool { return strings.Contains(a, b) || strings.Contains(b, a) }
	wantSerial := norm(u.Query().Get("serial"))
	wantMake, wantModel := norm(u.Hostname()), norm(u.Path)

	sawDevice := false
	for _, e := range entries {
		attr := func(name string) string {
			b, _ := os.ReadFile(filepath.Join(usbSysfs, e.Name(), name))
			return norm(string(b))
		}
		if attr("idVendor") == "" {
			continue // an interface entry, not a device
		}
		sawDevice = true
		if wantSerial != "" && attr("serial") == wantSerial {
			return reachUp
		}
		mfg, product := attr("manufacturer"), attr("product")
		if wantModel != "" && product != "" && overlap(product, wantModel) &&
			(wantMake == "" || mfg == "" || overlap(mfg, wantMake)) {
			return reachUp
		}
	}
	if !sawDevice {
		return reachUnknown // no USB devices visible at all, so we can't judge
	}
	return reachDown
}

// classifyReasons splits CUPS printer-state-reasons into the ones that stop
// printing (described in plain words) and mere notices. Per IPP, a keyword
// ending in -warning or -report is informational; -error is not.
func classifyReasons(reasons string) (blocking, notices []string) {
	for _, kw := range strings.Split(reasons, ",") {
		kw = strings.TrimSpace(kw)
		if kw == "" || kw == "none" {
			continue
		}
		severity := strings.TrimPrefix(severityRe.FindString(kw), "-")
		text, known := reasonText[severityRe.ReplaceAllString(kw, "")]
		switch {
		case offlineRe.MatchString(kw):
			blocking = append(blocking, fmt.Sprintf("reported offline (%s)", kw))
		case severity == "error", severity == "" && known:
			if !known {
				text = "printer error"
			}
			blocking = append(blocking, fmt.Sprintf("%s (%s)", text, kw))
		default:
			notices = append(notices, kw)
		}
	}
	return blocking, notices
}

type printerInfo struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Model     string `json:"model"`
	Available bool   `json:"available"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	Jobs      int    `json:"jobs"` // jobs waiting or printing
}

func getPrinterInfo(name string) printerInfo {
	info := printerInfo{Name: name, State: "unknown", Status: "Offline"}

	// The four CUPS queries are independent, so run them side by side.
	var (
		wg                     sync.WaitGroup
		pOut, aOut, oOut, jOut output
		pErr, aErr, oErr, vErr error
		reachable              reach
		uri                    string
	)
	wg.Add(5)
	go func() { defer wg.Done(); jOut, _ = run(10*time.Second, "lpstat", "-o", name) }()
	go func() { defer wg.Done(); pOut, pErr = run(10*time.Second, "lpstat", "-p", name) }()
	go func() { defer wg.Done(); aOut, aErr = run(10*time.Second, "lpstat", "-a", name) }()
	go func() { defer wg.Done(); oOut, oErr = run(10*time.Second, "lpoptions", "-p", name) }()
	go func() {
		defer wg.Done()
		var v output
		if v, vErr = run(10*time.Second, "lpstat", "-v", name); vErr == nil {
			_, uri, _ = strings.Cut(strings.TrimSpace(v.stdout), ": ")
			reachable = checkReachable(uri)
		}
	}()
	wg.Wait()

	for _, line := range strings.Split(jOut.stdout, "\n") {
		if queueJobRe.MatchString(line) {
			info.Jobs++
		}
	}
	if err := errors.Join(pErr, aErr, oErr, vErr); err != nil {
		// never let a status check break the page
		info.Status = "Unknown"
		info.Detail = "Status check failed: " + strings.ReplaceAll(err.Error(), "\n", "; ")
		return info
	}
	// A status command that fails or says nothing tells us nothing about the
	// printer: report "Unknown" rather than assuming it is fine.
	silent := strings.TrimSpace(pOut.stdout) == ""
	for _, o := range []output{pOut, aOut, oOut} {
		if o.code != 0 || silent {
			info.Status = "Unknown"
			info.Detail = "CUPS returned no status for this printer"
			if why, _, _ := strings.Cut(strings.TrimSpace(o.stderr), "\n"); why != "" {
				info.Detail += ": " + why
			}
			return info
		}
	}

	first, _, _ := strings.Cut(pOut.stdout, "\n")
	first = strings.ToLower(first)
	switch {
	case strings.Contains(first, "disabled"):
		info.State = "disabled"
	case strings.Contains(first, "now printing"):
		info.State = "printing"
	case strings.Contains(first, "idle"):
		info.State = "idle"
	}

	accepting := !strings.Contains(strings.ToLower(aOut.stdout), "not accepting")

	if m := modelRe.FindStringSubmatch(oOut.stdout); m != nil {
		info.Model = m[1]
	}
	reasons := "none"
	if m := reasonsRe.FindStringSubmatch(oOut.stdout); m != nil {
		reasons = strings.ToLower(m[1])
	}

	var problems []string
	if info.State == "disabled" {
		problems = append(problems, "paused/disabled in CUPS")
	}
	if !accepting {
		problems = append(problems, "not accepting jobs")
	}
	if reachable == reachDown {
		if strings.HasPrefix(uri, "usb:") {
			problems = append(problems, "USB printer not detected (unplugged or switched off)")
		} else {
			problems = append(problems, "not reachable on the network")
		}
	}
	blocking, notices := classifyReasons(reasons)
	for _, b := range blocking {
		if info.State == "disabled" && b == "reported offline (paused)" {
			continue // already said above
		}
		problems = append(problems, b)
	}

	if len(problems) > 0 {
		info.Detail = strings.Join(problems, "; ")
		return info
	}
	info.Available, info.Status = true, "Available"
	if info.State == "printing" {
		info.Detail = "Currently printing"
	} else if len(notices) > 0 {
		info.Detail = "Notice: " + strings.Join(notices, ", ")
	}
	return info
}

// printerCaps is what CUPS says a printer can do, from its option list.
type printerCaps struct {
	// Known is false when CUPS has no option list for the queue (a raw queue,
	// say). Nothing is restricted then.
	Known        bool     `json:"known"`
	Paper        []string `json:"paper"` // PageSize choices, e.g. A4, Letter
	PaperDefault string   `json:"paper_default"`
	Duplex       bool     `json:"duplex"`
	Color        bool     `json:"color"`
	Trays        []string `json:"trays"` // InputSlot choices other than the automatic one

	trayKey string
	fetched time.Time
}

var (
	capsCache = map[string]printerCaps{}
	capsMu    sync.Mutex
)

// getCaps returns a printer's capabilities, asking CUPS at most every capsTTL.
func getCaps(name string) printerCaps {
	capsMu.Lock()
	c, ok := capsCache[name]
	capsMu.Unlock()
	if ok && time.Since(c.fetched) < capsTTL {
		return c
	}
	list, err1 := run(10*time.Second, "lpoptions", "-p", name, "-l")
	attrs, err2 := run(10*time.Second, "lpoptions", "-p", name)
	if err1 != nil || err2 != nil {
		return printerCaps{Paper: []string{}, Trays: []string{}} // unknown; ask again next time
	}
	printerType := 0
	if m := typeRe.FindStringSubmatch(attrs.stdout); m != nil {
		printerType, _ = strconv.Atoi(m[1])
	}
	c = parseCaps(list.stdout, printerType)
	c.fetched = time.Now()
	capsMu.Lock()
	capsCache[name] = c
	capsMu.Unlock()
	return c
}

// parseCaps reads "lpoptions -l" output plus the CUPS printer-type bits
// (0x8 = can print colour, 0x10 = can print two-sided).
func parseCaps(optionList string, printerType int) printerCaps {
	c := printerCaps{Paper: []string{}, Trays: []string{}}
	for _, line := range strings.Split(optionList, "\n") {
		m := optLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		c.Known = true
		for _, choice := range strings.Fields(m[2]) {
			isDefault := strings.HasPrefix(choice, "*")
			choice = strings.TrimLeft(choice, "*")
			if !safeRe.MatchString(choice) {
				continue
			}
			switch m[1] {
			case "PageSize":
				if strings.HasPrefix(choice, "Custom") {
					continue
				}
				c.Paper = append(c.Paper, choice)
				if isDefault {
					c.PaperDefault = choice
				}
			case "InputSlot":
				c.trayKey = m[1]
				if !autoTrayRe.MatchString(choice) {
					c.Trays = append(c.Trays, choice)
				}
			}
		}
	}
	if c.Known {
		c.Color = printerType&0x8 != 0
		c.Duplex = printerType&0x10 != 0
	}
	return c
}

// manualTrayOption finds the printer's manual / bypass tray option from CUPS.
func manualTrayOption(printer string) (key, val string, ok bool) {
	r, _ := run(10*time.Second, "lpoptions", "-p", printer, "-l")
	for _, line := range strings.Split(r.stdout, "\n") {
		m := optLineRe.FindStringSubmatch(line)
		if m == nil || (m[1] != "InputSlot" && m[1] != "media-source") {
			continue
		}
		for _, opt := range strings.Fields(m[2]) {
			opt = strings.TrimLeft(opt, "*")
			if manualRe.MatchString(opt) && safeRe.MatchString(opt) {
				return m[1], opt, true
			}
		}
	}
	return "", "", false
}

// ----------------------------------------------------------------- routes ---
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // keep "B&W" readable; the page inserts text safely
	enc.Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string, detail ...string) {
	body := map[string]string{"error": msg}
	if len(detail) > 0 {
		body["detail"] = detail[0]
	}
	writeJSON(w, code, body)
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	a, name := sessionAccount(r), []byte(`""`)
	if a != nil {
		name, _ = json.Marshal(a.name)
	}
	page := strings.NewReplacer("{{SIGNED_IN}}", strconv.FormatBool(a != nil), "{{USER}}", string(name),
		"{{MAX_MB}}", strconv.Itoa(maxMB), "{{MAX_SHEETS}}", strconv.Itoa(maxSheets)).Replace(pageHTML)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	io.WriteString(w, page)
}

var statusSeen struct {
	sync.Mutex // held while asking, so requests arriving together share one answer
	at         time.Time
	body       map[string]any
}

func handleStatus(w http.ResponseWriter, _ *http.Request) {
	statusSeen.Lock()
	if statusSeen.body == nil || time.Since(statusSeen.at) > statusFresh {
		statusSeen.body = printerStatus()
		statusSeen.at = time.Now()
	}
	body := statusSeen.body // never changed once made
	statusSeen.Unlock()
	writeJSON(w, http.StatusOK, body)
}

func printerStatus() map[string]any {
	type entry struct {
		printerInfo
		Caps printerCaps `json:"caps"`
	}
	names := listPrinters()
	infos := make([]entry, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(2)
		go func() { defer wg.Done(); infos[i].printerInfo = getPrinterInfo(n) }()
		go func() { defer wg.Done(); infos[i].Caps = getCaps(n) }()
	}
	wg.Wait()
	_, cupsErr := cupsHealth()
	return map[string]any{"printers": infos, "max_sheets": maxSheets, "cups": cupsErr == nil}
}

// ---------------------------------------------------------------- health ----
// cupsHealth says whether cupsd answers, and how many printers it has. The
// answer is kept for a few seconds so probes cost little, and every change
// (lost, back) is written to the log once.
var cupsSeen struct {
	sync.Mutex
	at       time.Time
	known    bool
	printers int
	err      error
}

const cupsFresh = 10 * time.Second

func cupsHealth() (printers int, err error) {
	c := &cupsSeen
	c.Lock()
	defer c.Unlock()
	if c.known && time.Since(c.at) < cupsFresh {
		return c.printers, c.err
	}
	n, err := cupsPing()
	_, where := cupsEndpoint()
	switch {
	case err != nil && (!c.known || c.err == nil):
		log.Printf("CUPS is not reachable: %v", err)
	case err == nil && !c.known:
		log.Printf("CUPS answers at %s (%d printers)", where, n)
	case err == nil && c.err != nil:
		log.Printf("CUPS is reachable again at %s (%d printers), after %s", where, n, time.Since(cupsDownSince).Round(time.Second))
	}
	if err != nil && (!c.known || c.err == nil) {
		cupsDownSince = time.Now()
	}
	c.at, c.known, c.printers, c.err = time.Now(), true, n, err
	return n, err
}

var cupsDownSince time.Time

// GET /health: 200 when this server and CUPS both answer, 503 when CUPS does not.
func handleHealth(w http.ResponseWriter, _ *http.Request) {
	n, err := cupsHealth()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "cups": false, "error": "CUPS is not reachable: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cups": true, "printers": n})
}

// healthcheck is what "webprint -healthcheck" runs: it asks the server on this
// machine for /health and reports through the exit code, for Docker's
// HEALTHCHECK (the image has no curl).
func healthcheck(listen string) int {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		fmt.Println("unhealthy: LISTEN_ADDR is not host:port:", listen)
		return 1
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/health")
	if err != nil {
		fmt.Println("unhealthy: the web server does not answer:", err)
		return 1
	}
	defer resp.Body.Close()
	var body struct {
		Error    string `json:"error"`
		Printers int    `json:"printers"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body)
	if resp.StatusCode != http.StatusOK {
		if body.Error == "" {
			body.Error = "the web server answered HTTP " + strconv.Itoa(resp.StatusCode)
		}
		fmt.Println("unhealthy:", body.Error)
		return 1
	}
	fmt.Printf("healthy: web server and CUPS answer (%d printers)\n", body.Printers)
	return 0
}

// ------------------------------------------------------------------ users ---
// An account is one person who may print. PRINT_USERS lists them as
// "Name:password,Name:password"; with only PRINT_PASSWORD set there is a
// single unnamed account. Signing in asks for the password alone, so every
// password must be different: it is what tells the users apart.
type account struct{ name, password string }

// maxPassword is the longest password accepted, in bytes. Anything longer is
// turned away without being compared or counted as a wrong guess.
const maxPassword = 256

var accounts = loadAccounts(os.Getenv("PRINT_USERS"), os.Getenv("PRINT_PASSWORD"))

func loadAccounts(users, single string) []account {
	var list []account
	for _, entry := range strings.Split(users, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		name, pw, _ := strings.Cut(entry, ":")
		if name = strings.TrimSpace(name); name == "" || pw == "" {
			name, pw = "", "" // unusable: checkAccounts refuses it
		}
		list = append(list, account{name, pw})
	}
	if len(list) == 0 && single != "" {
		list = []account{{"", single}}
	}
	return list
}

// checkAccounts reports a list of users that cannot work.
func checkAccounts(list []account) error {
	names, passwords := map[string]bool{}, map[string]bool{}
	for i, a := range list {
		// Most likely a comma inside a password, which would otherwise leave that
		// user with a shorter password than intended. The entry itself is not
		// shown: it may be the rest of a password.
		if a.password == "" {
			return fmt.Errorf("PRINT_USERS: entry %d is not Name:password (a password can't contain a comma)", i+1)
		}
		if a.name != "" && (!safeRe.MatchString(a.name) || len(a.name) > 24) {
			return fmt.Errorf("PRINT_USERS: the name %q must be 1-24 letters, digits, dots, dashes or underscores", a.name)
		}
		if names[strings.ToLower(a.name)] {
			return fmt.Errorf("PRINT_USERS: the name %q is used twice", a.name)
		}
		if len(a.password) > maxPassword {
			return fmt.Errorf("PRINT_USERS: a password is longer than %d characters", maxPassword)
		}
		if passwords[a.password] {
			return errors.New("PRINT_USERS: two users have the same password; each needs their own")
		}
		names[strings.ToLower(a.name)], passwords[a.password] = true, true
	}
	return nil
}

// label is how an account's jobs are marked in CUPS (as job-billing), so the
// queue can say whose each one is even after a restart.
func (a *account) label() string {
	if a.name == "" {
		return "webprint"
	}
	return a.name
}

// findAccount returns the account a password belongs to, or nil. Every
// password is compared, each in constant time.
func findAccount(got string) *account {
	var found *account
	for i := range accounts {
		if subtle.ConstantTimeCompare([]byte(got), []byte(accounts[i].password)) == 1 {
			found = &accounts[i]
		}
	}
	return found
}

func passwordOK(got string) bool { return findAccount(got) != nil }

// ---------------------------------------------------------------- history ---
// A printRecord is one job sent through this service. The records are each
// user's print history (with file names, shown only to that user), and they
// tell the queue how much paper a waiting job needs.
type printRecord struct {
	ID       int    `json:"id"` // the CUPS job number
	Printer  string `json:"printer"`
	User     string `json:"user"` // the account's label
	File     string `json:"file"`
	Pages    int    `json:"pages"`
	Copies   int    `json:"copies"`
	Sheets   int    `json:"sheets"`
	TwoSided bool   `json:"two_sided"`
	Media    string `json:"media"`
	Colour   bool   `json:"colour"`
	SentAt   string `json:"sent_at"`     // RFC 3339
	State    string `json:"state"`       // printed, cancelled or failed once CUPS has said so; "" until then
	EndedAt  string `json:"finished_at"` // RFC 3339, with State
}

const maxRecords = 2000 // across all users; the oldest are dropped

var (
	records     []printRecord // oldest first
	recordsMu   sync.Mutex
	historyPath = os.Getenv("HISTORY_FILE")
)

func loadRecords() {
	if historyPath == "" {
		return
	}
	data, err := os.ReadFile(historyPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("history: %v", err)
		}
		return
	}
	recordsMu.Lock()
	defer recordsMu.Unlock()
	if err := json.Unmarshal(data, &records); err != nil {
		log.Printf("history: %s is not readable (%v); starting empty", historyPath, err)
		records = nil
	}
}

// replaceFile writes a file only this user can read, whole or not at all.
func replaceFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// saveRecords writes the history file; call it with recordsMu held.
func saveRecords() {
	if historyPath == "" {
		return
	}
	data, err := json.Marshal(records)
	if err == nil {
		err = replaceFile(historyPath, data)
	}
	if err != nil {
		log.Printf("history: %v", err)
		historyPath = "" // don't repeat the complaint for every job
	}
}

func addRecord(r printRecord) {
	recordsMu.Lock()
	defer recordsMu.Unlock()
	records = append(records, r)
	if len(records) > maxRecords {
		records = slices.Clone(records[len(records)-maxRecords:])
	}
	saveRecords()
}

// findRecord returns the newest record of a job (CUPS may reuse numbers after
// its own history is cleared).
func findRecord(printer string, id int) (printRecord, bool) {
	recordsMu.Lock()
	defer recordsMu.Unlock()
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].ID == id && records[i].Printer == printer {
			return records[i], true
		}
	}
	return printRecord{}, false
}

// sameJob guards against CUPS reusing a job number after its own history was
// cleared: a record and a CUPS job match only if created within minutes of
// each other (or if CUPS gave no time).
func sameJob(sentAt, cupsCreated string) bool {
	a, err1 := time.Parse(time.RFC3339, sentAt)
	b, err2 := time.Parse(time.RFC3339, cupsCreated)
	return err1 != nil || err2 != nil || a.Sub(b).Abs() < 10*time.Minute
}

// settleRecord notes how a job ended, so the history still knows after CUPS
// has forgotten the job. Call it with recordsMu held; it reports a change.
func settleRecord(rec printRecord, state, endedAt string) bool {
	for i := len(records) - 1; i >= 0; i-- {
		if r := &records[i]; r.ID == rec.ID && r.Printer == rec.Printer && r.SentAt == rec.SentAt {
			if r.State == state {
				return false
			}
			r.State, r.EndedAt = state, endedAt
			return true
		}
	}
	return false
}

// POST /api/history: the signed-in user's own prints, newest first, each with
// how it ended as far as CUPS can still say.
func handleHistory(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	who := authorize(w, r, r.PostFormValue("password"))
	if who == nil {
		return
	}
	recordsMu.Lock()
	var mine []printRecord
	for i := len(records) - 1; i >= 0 && len(mine) < 100; i-- {
		if records[i].User == who.label() {
			mine = append(mine, records[i])
		}
	}
	recordsMu.Unlock()

	// ask CUPS about the ones not known to have ended: one question per printer
	current := map[string]map[int]queueJob{}
	for _, rec := range mine {
		if _, asked := current[rec.Printer]; rec.State != "" || asked {
			continue
		}
		byID := map[int]queueJob{}
		if active, finished, err := printerQueue(rec.Printer); err == nil {
			for _, j := range finished {
				byID[j.ID] = j
			}
			for _, j := range active {
				byID[j.ID] = j
			}
		}
		current[rec.Printer] = byID
	}
	type entry struct {
		printRecord
		Rank   string `json:"rank"`   // place in line, while waiting
		Status string `json:"status"` // what CUPS says about it, if anything
	}
	out, changed := make([]entry, len(mine)), false
	recordsMu.Lock()
	for i, rec := range mine {
		e := entry{printRecord: rec}
		if j, ok := current[rec.Printer][rec.ID]; ok && rec.State == "" && sameJob(rec.SentAt, j.SentAt) {
			e.State, e.Rank, e.Status, e.EndedAt = j.State, j.Rank, j.Status, j.EndedAt
			if j.State == "printed" || j.State == "cancelled" || j.State == "failed" {
				changed = settleRecord(rec, j.State, j.EndedAt) || changed
			}
		}
		out[i] = e
	}
	if changed {
		saveRecords()
	}
	recordsMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"history": out})
}

// ------------------------------------------------------------- throttling ---
type failRecord struct {
	count       int
	since       time.Time // start of the current counting window
	lockedUntil time.Time
}

var (
	fails    = map[string]*failRecord{}
	failsAll failRecord               // everyone's wrong passwords together
	known    = map[string]time.Time{} // clients that signed in, and when: failsAll does not stop them
	failsMu  sync.Mutex

	trustedProxies = parseNets(envOr("TRUSTED_PROXIES", "127.0.0.0/8,::1/128"))
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func parseNets(list string) []*net.IPNet {
	var nets []*net.IPNet
	for _, s := range strings.Split(list, ",") {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(s)); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

func trustedProxy(ip net.IP) bool {
	return slices.ContainsFunc(trustedProxies, func(n *net.IPNet) bool { return n.Contains(ip) })
}

// clientIP is who a request is from. Behind a proxy or tunnel every request
// arrives from the proxy, which adds the address it saw to the end of
// X-Forwarded-For. Whatever stands before that came from the visitor and can
// say anything, so the list is read from the right, past our own proxies only.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0 && trustedProxy(ip); i-- {
		hop := net.ParseIP(strings.TrimSpace(hops[i]))
		if hop == nil {
			break
		}
		ip = hop
	}
	return ip.String()
}

// throttleKey is what wrong passwords are counted by: the address or, for
// IPv6, its /64, since one visitor usually has a whole /64 to pick from.
func throttleKey(ip string) string {
	if p := net.ParseIP(ip); p != nil && p.To4() == nil {
		return p.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip
}

// lockedFor says how much longer a client is locked out (0 = not locked).
func lockedFor(ip string, now time.Time) time.Duration {
	failsMu.Lock()
	defer failsMu.Unlock()
	key := throttleKey(ip)
	var wait time.Duration
	if f := fails[key]; f != nil {
		wait = f.lockedUntil.Sub(now)
	}
	if _, ok := known[key]; !ok {
		wait = max(wait, failsAll.lockedUntil.Sub(now))
	}
	return max(wait, 0)
}

// note counts one more failure and reports whether it reached the limit.
func (f *failRecord) note(limit int, now time.Time) bool {
	if now.Sub(f.since) > failWindow {
		f.count, f.since = 0, now
	}
	f.count++
	if f.count < limit {
		return false
	}
	f.count, f.since, f.lockedUntil = 0, now, now.Add(lockFor)
	return true
}

// noteFailure counts a wrong password and reports whether it locked the client out.
func noteFailure(ip string, now time.Time) bool {
	failsMu.Lock()
	defer failsMu.Unlock()
	if len(fails) > 10000 { // forget clients whose window and lock have both passed
		for k, f := range fails {
			if now.Sub(f.since) > failWindow && now.After(f.lockedUntil) {
				delete(fails, k)
			}
		}
	}
	if failsAll.note(maxFailsAll, now) {
		log.Printf("%d wrong passwords within %s: clients that have not signed in before are turned away for %s", maxFailsAll, failWindow, lockFor)
	}
	key := throttleKey(ip)
	if fails[key] == nil {
		fails[key] = &failRecord{since: now}
	}
	return fails[key].note(maxFails, now)
}

// noteSuccess remembers a client that gave a right password. It does not
// forget the wrong ones: if it did, a user could guess at other people's
// passwords for ever by giving their own in between.
func noteSuccess(ip string, now time.Time) {
	failsMu.Lock()
	defer failsMu.Unlock()
	if len(known) >= 10000 {
		for k, at := range known {
			if now.Sub(at) > 24*time.Hour {
				delete(known, k)
			}
		}
	}
	known[throttleKey(ip)] = now
}

// --------------------------------------------------------------- sessions ---
// Signing in on the page sets a cookie holding a random token. What it stands
// for is kept here, under the token's hash, so signing out really ends it.
// Changing a user's password ends that user's sessions.
const (
	sessionCookie = "webprint_session"
	sessionShort  = 12 * time.Hour
	sessionLong   = 30 * 24 * time.Hour // "keep me signed in"
	// A user's oldest session ends when they start more than this many.
	maxUserSessions = 50
)

type session struct {
	User  string `json:"user"`
	Check string `json:"check"` // the password, keyed with the token: neither this file nor the cookie alone helps to guess it
	Until int64  `json:"until"` // Unix time
}

var (
	sessions    = map[string]session{} // by tokenHash
	sessionsMu  sync.Mutex
	sessionPath = os.Getenv("SESSION_FILE")
)

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *account) check(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(a.password))
	return hex.EncodeToString(mac.Sum(nil))
}

func loadSessions() {
	if sessionPath == "" {
		return
	}
	data, err := os.ReadFile(sessionPath)
	if err == nil {
		sessionsMu.Lock()
		defer sessionsMu.Unlock()
		err = json.Unmarshal(data, &sessions)
		if sessions == nil {
			sessions = map[string]session{}
		}
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("sessions: %v; everyone has to sign in again", err)
	}
}

// saveSessions writes the session file; call it with sessionsMu held.
func saveSessions() {
	if sessionPath == "" {
		return
	}
	data, err := json.Marshal(sessions)
	if err == nil {
		err = replaceFile(sessionPath, data)
	}
	if err != nil {
		log.Printf("sessions: %v", err)
	}
}

// newSession starts a session and returns its token.
func newSession(a *account, ttl time.Duration) string {
	id := make([]byte, 32)
	rand.Read(id)
	token, now := hex.EncodeToString(id), time.Now()

	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	mine, oldest := 0, ""
	for key, s := range sessions {
		if now.Unix() > s.Until {
			delete(sessions, key)
		} else if s.User == a.name {
			if mine++; oldest == "" || s.Until < sessions[oldest].Until {
				oldest = key
			}
		}
	}
	if mine >= maxUserSessions {
		delete(sessions, oldest)
	}
	sessions[tokenHash(token)] = session{User: a.name, Check: a.check(token), Until: now.Add(ttl).Unix()}
	saveSessions()
	return token
}

// endSession forgets the session a request carries, if any.
func endSession(r *http.Request) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return
	}
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	if key := tokenHash(c.Value); sessions[key].Until != 0 {
		delete(sessions, key)
		saveSessions()
	}
}

// sessionAccount returns whose valid session a request carries, or nil.
func sessionAccount(r *http.Request) *account {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	sessionsMu.Lock()
	s, ok := sessions[tokenHash(c.Value)]
	sessionsMu.Unlock()
	if !ok || time.Now().Unix() > s.Until {
		return nil
	}
	for i := range accounts {
		a := &accounts[i]
		if a.name == s.User && subtle.ConstantTimeCompare([]byte(s.Check), []byte(a.check(c.Value))) == 1 {
			return a
		}
	}
	return nil
}

// sameSite reports whether a request comes from this site's own pages. The
// cookie is SameSite=Strict already; this is a second check for requests that
// change something.
func sameSite(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin" || site == "none"
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // not sent by a browser page
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Host == r.Host || u.Host == r.Header.Get("X-Forwarded-Host"))
}

// refuseOtherSite answers a request that another site's page sent, and reports
// whether it did.
func refuseOtherSite(w http.ResponseWriter, r *http.Request) bool {
	if sameSite(r) {
		return false
	}
	fail(w, http.StatusForbidden, "Request from another site refused")
	return true
}

// authorize says who a request is from: the owner of its session cookie, or
// of the password it carries. When it returns nil it has already answered.
func authorize(w http.ResponseWriter, r *http.Request, got string) *account {
	if a := sessionAccount(r); a != nil {
		if r.Method == http.MethodPost && refuseOtherSite(w, r) {
			return nil
		}
		return a
	}
	if got == "" { // no credentials at all is not a wrong guess
		fail(w, http.StatusUnauthorized, "Sign in to continue")
		return nil
	}
	return checkPassword(w, r, got)
}

// checkPassword finds whose password this is, counting wrong ones per client.
// When it returns nil it has already answered (401, or 429 while the client
// is locked out).
func checkPassword(w http.ResponseWriter, r *http.Request, got string) *account {
	ip, now := clientIP(r), time.Now()
	tooMany := func(wait time.Duration) {
		minutes := int((wait + time.Minute - 1) / time.Minute)
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		unit := "minutes"
		if minutes == 1 {
			unit = "minute"
		}
		fail(w, http.StatusTooManyRequests, fmt.Sprintf("Too many wrong passwords. Try again in %d %s.", minutes, unit))
	}
	if wait := lockedFor(ip, now); wait > 0 {
		tooMany(wait)
		return nil
	}
	if len(got) > maxPassword {
		fail(w, http.StatusBadRequest, tooLongPassword)
		return nil
	}
	if a := findAccount(got); a != nil {
		noteSuccess(ip, now)
		return a
	}
	if noteFailure(ip, now) {
		audit(ip, "locked_out", "detail", fmt.Sprintf("%d wrong passwords; locked for %s", maxFails, lockFor))
		tooMany(lockFor)
		return nil
	}
	audit(ip, "wrong_password", "path", r.URL.Path)
	fail(w, http.StatusUnauthorized, "Wrong password")
	return nil
}

const tooLongPassword = "That is too long to be a password."

// POST /api/login (password, remember): starts a session for whoever the
// password belongs to.
func handleLogin(w http.ResponseWriter, r *http.Request) {
	if refuseOtherSite(w, r) { // else a page could sign someone in as its own user, and see what they print
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	err := r.ParseForm()
	if err == nil && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		err = r.ParseMultipartForm(1 << 16)
	}
	if err != nil { // more than a password could ever need
		fail(w, http.StatusRequestEntityTooLarge, tooLongPassword)
		return
	}
	a := checkPassword(w, r, r.PostFormValue("password"))
	if a == nil {
		return
	}
	c := &http.Cookie{Name: sessionCookie, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"}
	ttl := sessionShort
	if r.PostFormValue("remember") == "on" {
		ttl = sessionLong
		c.MaxAge = int(ttl / time.Second)
	}
	c.Value = newSession(a, ttl)
	http.SetCookie(w, c)
	audit(clientIP(r), "sign_in", "user", a.name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": a.name})
}

// POST /api/logout: ends this device's session.
func handleLogout(w http.ResponseWriter, r *http.Request) {
	if refuseOtherSite(w, r) {
		return
	}
	endSession(r)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true,
		SameSite: http.SameSiteStrictMode})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ------------------------------------------------------------------ audit ---
var (
	auditMu   sync.Mutex
	auditPath = os.Getenv("AUDIT_LOG")
)

const auditMaxBytes = 5 << 20 // the file is then moved aside to <name>.1

// audit records one event as a line of JSON: on stderr always, and appended
// to AUDIT_LOG if that is set. kv is key, value, key, value...
func audit(ip, action string, kv ...any) {
	entry := map[string]any{"time": time.Now().Format(time.RFC3339), "ip": ip, "action": action}
	for i := 0; i+1 < len(kv); i += 2 {
		if key, ok := kv[i].(string); ok && kv[i+1] != "" && kv[i+1] != 0 {
			entry[key] = kv[i+1]
		}
	}
	var line strings.Builder
	enc := json.NewEncoder(&line)
	enc.SetEscapeHTML(false)
	enc.Encode(entry)

	auditMu.Lock()
	defer auditMu.Unlock()
	log.Print("audit ", strings.TrimSpace(line.String()))
	if auditPath == "" {
		return
	}
	if st, err := os.Stat(auditPath); err == nil && st.Size() > auditMaxBytes {
		os.Rename(auditPath, auditPath+".1")
	}
	f, err := os.OpenFile(auditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("audit log: %v", err)
		auditPath = "" // don't repeat the complaint for every event
		return
	}
	f.WriteString(line.String())
	f.Close()
}

func uploadError(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("File too large (max %d MB)", maxMB))
		return
	}
	fail(w, http.StatusBadRequest, "Bad upload")
}

// ---------------------------------------------------------------- uploads ---
// An upload is one received file plus what has been worked out about it.
// Files uploaded for a preview are kept for a while under a random token, so
// printing afterwards needs no second upload and no second conversion.
type upload struct {
	token, dir, src, ext, filename string
	owner                          string // the label of the user whose file it is

	start sync.Once
	ready chan struct{} // closed when prepare has finished; the next four fields are then final
	// printable is the file handed to lp: the PDF, or the image as uploaded.
	printable           string
	pages               int // 0 if unknown
	failMsg, failDetail string

	mu       sync.Mutex
	lastUsed time.Time
	busy     int        // being prepared, rendered or printed; never swept while > 0
	renderMu sync.Mutex // one page render at a time
}

var (
	workDir     string // where uploads live; emptied at start, so nothing survives a crash
	uploads     = map[string]*upload{}
	onDisk      = map[string]int{} // how many uploads each user has on disk, kept or being printed
	uploadsMu   sync.Mutex
	convertSlot = make(chan struct{}, 1) // LibreOffice runs one at a time
)

func (u *upload) hold(n int) {
	u.mu.Lock()
	u.busy += n
	u.lastUsed = time.Now()
	u.mu.Unlock()
}

func (u *upload) isPDF() bool { return strings.HasSuffix(u.printable, ".pdf") }

// prepare converts a document to PDF if needed and counts the pages. It runs
// once per upload, in the background; wait on u.ready for the outcome.
func (u *upload) prepare() {
	u.start.Do(func() {
		u.hold(1)
		go func() {
			defer u.hold(-1)
			defer close(u.ready)
			u.printable, u.pages = u.src, 1
			if u.ext == ".doc" || u.ext == ".docx" {
				convertSlot <- struct{}{}
				conv, err := run(convertTimeout, "soffice", "-env:UserInstallation=file://"+u.dir+"/lo",
					"--headless", "--convert-to", "pdf", "--outdir", u.dir, u.src)
				<-convertSlot
				if errors.Is(err, errTimeout) {
					u.failMsg = "Document conversion timed out"
					return
				}
				u.printable = filepath.Join(u.dir, "upload.pdf")
				if _, statErr := os.Stat(u.printable); statErr != nil {
					detail := conv.stderr
					if err != nil {
						detail = err.Error()
					}
					u.failMsg, u.failDetail = "Could not convert document", tail(detail, 300)
					return
				}
			}
			if u.isPDF() {
				u.pages = 0
				if res, err := run(20*time.Second, "pdfinfo", u.printable); err == nil {
					if m := pdfPagesRe.FindStringSubmatch(res.stdout); m != nil {
						u.pages, _ = strconv.Atoi(m[1])
					}
				}
			}
		}()
	})
}

// describe is the JSON view of an upload for the page.
func (u *upload) describe() map[string]any {
	out := map[string]any{"token": u.token, "state": "processing"}
	select {
	case <-u.ready:
		if u.failMsg != "" {
			out["state"], out["error"] = "failed", u.failMsg
			if u.failDetail != "" {
				out["detail"] = u.failDetail
			}
		} else {
			out["state"], out["pages"], out["pdf"] = "ready", u.pages, u.isPDF()
		}
	default:
	}
	return out
}

// claimUpload makes room for one more file of this user's, dropping their
// oldest idle one if they are at the limit. It reports false when every one of
// them is still in use.
func claimUpload(owner string) bool {
	uploadsMu.Lock()
	defer uploadsMu.Unlock()
	if onDisk[owner] >= maxUserUploads {
		var oldest *upload
		for _, o := range uploads {
			o.mu.Lock()
			if o.owner == owner && o.busy == 0 && (oldest == nil || o.lastUsed.Before(oldest.lastUsed)) {
				oldest = o
			}
			o.mu.Unlock()
		}
		if oldest == nil {
			return false
		}
		delete(uploads, oldest.token)
		dropUpload(oldest.owner, oldest.dir)
	}
	onDisk[owner]++
	return true
}

// dropUpload deletes a claimed upload's files and gives its place back. Call
// it with uploadsMu held.
func dropUpload(owner, dir string) {
	if dir != "" {
		os.RemoveAll(dir)
	}
	if onDisk[owner]--; onDisk[owner] <= 0 {
		delete(onDisk, owner)
	}
}

// keepUpload files an upload under a new token.
func keepUpload(u *upload) {
	id := make([]byte, 16)
	rand.Read(id)
	u.token = hex.EncodeToString(id)
	uploadsMu.Lock()
	uploads[u.token] = u
	uploadsMu.Unlock()
}

// findUpload returns a kept upload and marks it used; with hold it also pins
// it, and the caller must call hold(-1) when done.
func findUpload(token string, hold bool) *upload {
	uploadsMu.Lock()
	defer uploadsMu.Unlock()
	u := uploads[token]
	if u != nil {
		n := 0
		if hold {
			n = 1
		}
		u.hold(n)
	}
	return u
}

// sweepUploads removes kept uploads that have not been used for uploadTTL
// (or all idle ones, at shutdown).
func sweepUploads(all bool) {
	uploadsMu.Lock()
	defer uploadsMu.Unlock()
	for token, u := range uploads {
		u.mu.Lock()
		idle := u.busy == 0 && (all || time.Since(u.lastUsed) > uploadTTL)
		u.mu.Unlock()
		if idle {
			delete(uploads, token)
			dropUpload(u.owner, u.dir)
		}
	}
}

// maxFields is far more form fields than the page or the helper sends.
const maxFields = 64

// receive reads a form post: small fields into a map and the file, if there
// is one, to disk as a new upload (checked for type and signature). Who is
// asking is settled before any of the file is stored, so a password sent in
// the form has to come before the file. On failure it answers the request itself.
func receive(w http.ResponseWriter, r *http.Request) (form map[string]string, u *upload, who *account, ok bool) {
	form = map[string]string{}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		// a plain urlencoded POST: there can be no file
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		r.ParseForm()
		for k, v := range r.PostForm {
			form[k] = v[0]
		}
		if who = authorize(w, r, form["password"]); who == nil {
			return nil, nil, nil, false
		}
		return form, nil, who, true
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(maxMB)<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, "Bad upload")
		return nil, nil, nil, false
	}

	dir, claimed := "", "" // claimed: whose place to give back if this fails
	defer func() {
		if claimed != "" {
			uploadsMu.Lock()
			dropUpload(claimed, dir)
			uploadsMu.Unlock()
		}
	}()
	// signIn settles who is asking and claims a place for their file
	signIn := func() bool {
		a := authorize(w, r, form["password"])
		if a == nil {
			// Let the sender finish: most clients read the answer only then.
			io.Copy(io.Discard, r.Body)
			return false
		}
		if !claimUpload(a.label()) {
			fail(w, http.StatusTooManyRequests, "Too many of your files are still being worked on. Try again in a moment.")
			io.Copy(io.Discard, r.Body)
			return false
		}
		who, claimed = a, a.label()
		return true
	}

	// Stream the form: small fields into a map, the file straight to disk.
	conn := http.NewResponseController(w)
	filename, haveFile, raw := "", false, ""
	for count := 0; ; count++ {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			uploadError(w, err)
			return nil, nil, nil, false
		}
		if count >= maxFields {
			fail(w, http.StatusBadRequest, "Bad upload")
			return nil, nil, nil, false
		}
		name := part.FormName()
		if name == "file" && part.FileName() != "" && !haveFile {
			if !signIn() {
				return nil, nil, nil, false
			}
			conn.SetReadDeadline(time.Now().Add(uploadTimeout))
			if dir, err = os.MkdirTemp(workDir, "print-"); err != nil {
				fail(w, http.StatusInternalServerError, "Server error", err.Error())
				return nil, nil, nil, false
			}
			raw = filepath.Join(dir, "upload.bin")
			f, err := os.Create(raw)
			if err != nil {
				fail(w, http.StatusInternalServerError, "Server error", err.Error())
				return nil, nil, nil, false
			}
			_, err = io.Copy(f, part)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				uploadError(w, err)
				return nil, nil, nil, false
			}
			filename, haveFile = part.FileName(), true
			continue
		}
		b, err := io.ReadAll(io.LimitReader(part, 4096))
		if err != nil {
			uploadError(w, err)
			return nil, nil, nil, false
		}
		if _, dup := form[name]; !dup {
			form[name] = string(b)
		}
	}
	conn.SetReadDeadline(time.Time{}) // all read; the answer may take its time

	if !haveFile {
		who = authorize(w, r, form["password"])
		return form, nil, who, who != nil
	}
	ext := strings.ToLower(filepath.Ext(filename))
	sigs, known := magic[ext]
	if !known {
		fail(w, http.StatusBadRequest, "Allowed types: pdf, docx, doc, jpg, jpeg, png")
		return nil, nil, nil, false
	}
	src := filepath.Join(dir, "upload"+ext)
	if err := os.Rename(raw, src); err != nil {
		fail(w, http.StatusInternalServerError, "Server error", err.Error())
		return nil, nil, nil, false
	}
	head := make([]byte, 8)
	if fh, err := os.Open(src); err == nil {
		n, _ := io.ReadFull(fh, head)
		head = head[:n]
		fh.Close()
	}
	if !slices.ContainsFunc(sigs, func(sig string) bool { return strings.HasPrefix(string(head), sig) }) {
		fail(w, http.StatusBadRequest, "File content doesn't match its extension")
		return nil, nil, nil, false
	}
	claimed = ""
	return form, &upload{dir: dir, src: src, ext: ext, filename: filename, owner: who.label(),
		ready: make(chan struct{}), lastUsed: time.Now()}, who, true
}

// POST /api/preview (password, file): keeps the file and starts preparing it.
// The answer carries a token for GET /api/preview/{token}, for the page
// images, and for printing the same file without uploading it again.
func handlePreview(w http.ResponseWriter, r *http.Request) {
	_, u, _, ok := receive(w, r)
	if !ok {
		return
	}
	if u == nil {
		fail(w, http.StatusBadRequest, "No file uploaded")
		return
	}
	keepUpload(u)
	u.prepare()
	select { // most files are ready at once; spare the page a second request
	case <-u.ready:
	case <-time.After(1500 * time.Millisecond):
	}
	writeJSON(w, http.StatusOK, u.describe())
}

// The token is a 128-bit random value given only to the (authenticated)
// uploader, so it doubles as the permission to read the preview.
func handlePreviewInfo(w http.ResponseWriter, r *http.Request) {
	u := findUpload(r.PathValue("token"), false)
	if u == nil {
		fail(w, http.StatusNotFound, "That upload has expired")
		return
	}
	writeJSON(w, http.StatusOK, u.describe())
}

// GET /api/preview/{token}/page/{n}: page n as a PNG, drawn on first request
// with pdftoppm (poppler-utils) and then served from disk.
func handlePreviewPage(w http.ResponseWriter, r *http.Request) {
	u := findUpload(r.PathValue("token"), true)
	if u == nil {
		fail(w, http.StatusNotFound, "That upload has expired")
		return
	}
	defer u.hold(-1)
	select {
	case <-u.ready:
	default:
		fail(w, http.StatusConflict, "The file is still being prepared")
		return
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 || (u.pages > 0 && n > u.pages) || u.failMsg != "" || !u.isPDF() {
		fail(w, http.StatusNotFound, "No such page")
		return
	}
	// greyscale unless ?color=1, to match how the job will be printed
	colour := r.URL.Query().Get("color") == "1"
	png := filepath.Join(u.dir, fmt.Sprintf("page-%d.png", n))
	if colour {
		png = filepath.Join(u.dir, fmt.Sprintf("page-%d-colour.png", n))
	}
	u.renderMu.Lock()
	if _, statErr := os.Stat(png); statErr != nil {
		page := strconv.Itoa(n)
		args := []string{"-png", "-scale-to", "1100", "-f", page, "-l", page, "-singlefile"}
		if !colour {
			args = append(args, "-gray")
		}
		args = append(args, u.printable, strings.TrimSuffix(png, ".png"))
		res, err := run(30*time.Second, "pdftoppm", args...)
		if _, statErr := os.Stat(png); err != nil || statErr != nil {
			u.renderMu.Unlock()
			detail := strings.TrimSpace(res.stderr)
			if err != nil {
				detail = err.Error()
			}
			fail(w, http.StatusInternalServerError, "Could not draw the preview", tail(detail, 300))
			return
		}
	}
	u.renderMu.Unlock()
	w.Header().Set("Cache-Control", "private, max-age=600")
	http.ServeFile(w, r, png)
}

// ------------------------------------------------------------------ queue ---
type queueJob struct {
	ID        int    `json:"id"`
	Printer   string `json:"printer"`
	Rank      string `json:"rank"`           // "active" while printing, then 1st, 2nd, ...
	State     string `json:"state"`          // waiting, printing, held, stopped; or printed, cancelled, failed
	User      string `json:"user"`           // which of this service's users sent it; "" if it came from elsewhere
	Mine      bool   `json:"mine"`           // sent by whoever is asking
	Sheets    int    `json:"sheets"`         // sheets of paper it needs, when known
	Name      string `json:"name,omitempty"` // the file name, on the asker's own jobs only
	Owner     string `json:"-"`              // the CUPS owner and the document name stay on the server:
	Title     string `json:"-"`              // the queue shows who is waiting, not what they print
	SizeKB    int    `json:"size_kb"`
	Submitted string `json:"submitted"`    // as CUPS prints it (command line fallback only)
	SentAt    string `json:"submitted_at"` // RFC 3339, when known
	EndedAt   string `json:"finished_at"`  // RFC 3339, for finished jobs
	Status    string `json:"status"`       // what CUPS says about the job, if anything
}

var jobAttrs = []string{"job-id", "job-name", "job-billing", "job-state", "job-state-reasons", "job-originating-user-name",
	"job-k-octets", "time-at-creation", "time-at-completed", "job-printer-state-message"}

func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

// jobFromIPP turns one job's IPP attributes into a queueJob.
func jobFromIPP(g ippGroup) queueJob {
	j := queueJob{ID: g.num("job-id"), Title: g.str("job-name"), Owner: g.str("job-originating-user-name"), User: g.str("job-billing"),
		SizeKB: g.num("job-k-octets"), Status: g.str("job-printer-state-message")}
	if t := g.num("time-at-creation"); t > 0 {
		j.SentAt = time.Unix(int64(t), 0).Format(time.RFC3339)
	}
	if t := g.num("time-at-completed"); t > 0 {
		j.EndedAt = time.Unix(int64(t), 0).Format(time.RFC3339)
	}
	reasons := strings.Join(slices.DeleteFunc(g.strs("job-state-reasons"), func(s string) bool { return s == "none" }), ", ")
	switch g.num("job-state") {
	case jobProcessing:
		j.State = "printing"
	case jobHeld:
		j.State = "held"
	case jobStopped:
		j.State = "stopped"
	case jobCompleted:
		j.State, j.Status = "printed", ""
	case jobCanceled:
		j.State, j.Status = "cancelled", ""
	case jobAborted:
		j.State = "failed"
		if j.Status == "" {
			j.Status = reasons
		}
	default:
		j.State = "waiting"
	}
	return j
}

// queueViaIPP asks CUPS directly: the jobs waiting or printing, and the last
// few that finished, each with how it ended.
func queueViaIPP(printer string) (active, finished []queueJob, err error) {
	open, err := ippGetJobs(printer, "not-completed", jobAttrs...)
	if err != nil {
		return nil, nil, err
	}
	active = []queueJob{}
	place := 0
	for _, g := range open {
		j := jobFromIPP(g)
		if j.State == "printing" {
			j.Rank = "active"
		} else {
			place++
			j.Rank = ordinal(place)
		}
		active = append(active, j)
	}
	sort.SliceStable(active, func(a, b int) bool { return active[a].Rank == "active" && active[b].Rank != "active" })

	finished = []queueJob{}
	if done, err := ippGetJobs(printer, "completed", jobAttrs...); err == nil {
		for _, g := range done {
			finished = append(finished, jobFromIPP(g))
		}
		sort.SliceStable(finished, func(a, b int) bool { return finished[a].EndedAt > finished[b].EndedAt })
	}
	return active, finished, nil
}

// printerQueue lists a printer's jobs. CUPS is asked directly (IPP); if that
// fails the command line tools are used instead, which cannot report finished
// jobs: lpstat gives owner, size, time and status message, and lpq (cups-bsd,
// optional) adds the document name and queue position.
func printerQueue(printer string) (active, finished []queueJob, err error) {
	if active, finished, err = queueViaIPP(printer); err == nil {
		return active, finished, nil
	}
	var (
		wg      sync.WaitGroup
		st, bsd output
		stErr   error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		st, stErr = run(10*time.Second, "lpstat", "-l", "-W", "not-completed", "-o", printer)
	}()
	go func() { defer wg.Done(); bsd, _ = run(10*time.Second, "lpq", "-P", printer) }()
	wg.Wait()
	if stErr != nil {
		return nil, nil, stErr
	}
	if st.code != 0 {
		why, _, _ := strings.Cut(strings.TrimSpace(st.stderr), "\n")
		return nil, nil, errors.New(why)
	}
	return parseQueue(st.stdout, bsd.stdout), []queueJob{}, nil
}

// parseQueue combines the output of "lpstat -l -o" and (optionally) "lpq".
func parseQueue(lpstatOut, lpqOut string) []queueJob {
	jobs := []queueJob{}
	index := map[int]int{} // job id -> position in jobs
	for _, line := range strings.Split(lpstatOut, "\n") {
		if m := queueJobRe.FindStringSubmatch(line); m != nil {
			id, _ := strconv.Atoi(m[2])
			size, _ := strconv.Atoi(m[4])
			job := queueJob{ID: id, State: "waiting", Owner: m[3], SizeKB: (size + 1023) / 1024, Submitted: strings.TrimSpace(m[5])}
			if t, err := time.ParseInLocation(time.ANSIC, job.Submitted, time.Local); err == nil {
				job.SentAt = t.Format(time.RFC3339)
			}
			index[id] = len(jobs)
			jobs = append(jobs, job)
		} else if msg, ok := strings.CutPrefix(strings.TrimSpace(line), "Status:"); ok && len(jobs) > 0 {
			jobs[len(jobs)-1].Status = strings.TrimSpace(msg)
		}
	}

	// lpq rows: Rank Owner Job File(s)... <n> bytes, already in queue order
	position := map[int]int{}
	for i, line := range strings.Split(lpqOut, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || f[len(f)-1] != "bytes" {
			continue
		}
		id, err := strconv.Atoi(f[2])
		at, known := index[id]
		if err != nil || !known {
			continue
		}
		jobs[at].Rank, jobs[at].Title = f[0], strings.Join(f[3:len(f)-2], " ")
		if f[0] == "active" {
			jobs[at].State = "printing"
		}
		position[id] = i + 1
	}
	sort.SliceStable(jobs, func(a, b int) bool {
		pa, pb := position[jobs[a].ID], position[jobs[b].ID]
		return pa != 0 && (pb == 0 || pa < pb)
	})
	return jobs
}

// POST /api/queue (printer, optional): the jobs of one printer, or of all of
// them. Job names can be private, so unlike the bare job count in /api/status
// this needs a session or the password.
func handleQueue(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	who := authorize(w, r, r.PostFormValue("password"))
	if who == nil {
		return
	}
	names := listPrinters()
	if printer := r.PostFormValue("printer"); printer != "" {
		if !slices.Contains(names, printer) {
			fail(w, http.StatusBadRequest, "Unknown printer")
			return
		}
		names = []string{printer}
	}
	type result struct {
		active, finished []queueJob
		err              error
	}
	results := make([]result, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, f, err := printerQueue(name)
			for _, list := range [][]queueJob{a, f} {
				for k := range list {
					j := &list[k]
					j.Printer = name
					rec, known := findRecord(name, j.ID)
					if known {
						j.Sheets = rec.Sheets
						if j.User == "" {
							j.User = rec.User
						}
					}
					if j.Mine = j.User == who.label(); j.Mine {
						if j.Name = j.Title; known {
							j.Name = rec.File
						}
					}
					if j.User == "webprint" { // the single unnamed account
						j.User = ""
					}
				}
			}
			results[i] = result{a, f, err}
		}()
	}
	wg.Wait()

	active, finished := []queueJob{}, []queueJob{}
	var firstErr error
	failed := 0
	for _, res := range results {
		if res.err != nil {
			failed++
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		active = append(active, res.active...)
		finished = append(finished, res.finished...)
	}
	if failed > 0 && failed == len(results) {
		fail(w, http.StatusInternalServerError, "Could not read the queue", firstErr.Error())
		return
	}
	sort.SliceStable(finished, func(a, b int) bool { return finished[a].EndedAt > finished[b].EndedAt })
	if len(finished) > 8 {
		finished = finished[:8]
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": active, "finished": finished})
}

// POST /api/cancel (printer, id): cancels one of your own waiting or printing jobs.
func handleCancel(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	who := authorize(w, r, r.PostFormValue("password"))
	if who == nil {
		return
	}
	printer := r.PostFormValue("printer")
	id, err := strconv.Atoi(r.PostFormValue("id"))
	if err != nil || id < 1 || !slices.Contains(listPrinters(), printer) {
		fail(w, http.StatusBadRequest, "Unknown printer or job")
		return
	}
	// whose job is it? CUPS says (job-billing); failing that, our own record
	sender, found := "", false
	if active, _, err := printerQueue(printer); err == nil {
		for _, j := range active {
			if j.ID == id {
				sender, found = j.User, true
			}
		}
	}
	if rec, ok := findRecord(printer, id); ok && sender == "" {
		sender = rec.User
	}
	if !found {
		fail(w, http.StatusConflict, "That job is no longer in the queue")
		return
	}
	if sender != who.label() {
		fail(w, http.StatusForbidden, "You can only cancel your own jobs")
		return
	}
	job := printer + "-" + strconv.Itoa(id)
	res, err := run(15*time.Second, "cancel", job)
	if err != nil || res.code != 0 {
		detail := strings.TrimPrefix(strings.TrimSpace(res.stderr), "cancel: ")
		if err != nil {
			detail = err.Error()
		}
		audit(clientIP(r), "cancel_failed", "user", who.name, "printer", printer, "job", id, "detail", detail)
		if strings.Contains(detail, "Forbidden") || strings.Contains(detail, "Unauthorized") {
			detail += ". Under Docker the service's user must also exist on the host (see docker-compose.yml)"
		}
		fail(w, http.StatusConflict, "Could not cancel that job", detail)
		return
	}
	audit(clientIP(r), "cancel", "user", who.name, "printer", printer, "job", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Cancelled job " + job})
}

// ------------------------------------------------------------------ print ---
// POST /print takes the file itself, or upload=<token> for a file already
// sent to /api/preview.
func handlePrint(w http.ResponseWriter, r *http.Request) {
	form, u, who, ok := receive(w, r)
	if !ok {
		return
	}
	oneShot := u != nil // a file sent with this request is removed after printing
	if u != nil {
		u.hold(1)
	} else if token := form["upload"]; token != "" {
		if u = findUpload(token, true); u == nil {
			fail(w, http.StatusGone, "That upload has expired. Choose the file again.")
			return
		}
	} else {
		fail(w, http.StatusBadRequest, "No file uploaded")
		return
	}
	release := func() {
		u.hold(-1)
		if oneShot {
			uploadsMu.Lock()
			dropUpload(u.owner, u.dir)
			uploadsMu.Unlock()
		}
	}
	handedOff := false // once true, the background job releases the upload
	defer func() {
		if !handedOff {
			release()
		}
	}()
	get := func(key, def string) string {
		if v, ok := form[key]; ok {
			return v
		}
		return def
	}

	printer := form["printer"]
	if !slices.Contains(listPrinters(), printer) {
		fail(w, http.StatusBadRequest, "Unknown printer")
		return
	}
	copies, err := strconv.Atoi(strings.TrimSpace(get("copies", "1")))
	if err != nil {
		fail(w, http.StatusBadRequest, "Invalid copies")
		return
	}
	copies = max(1, min(20, copies))

	duplex := get("duplex", "on") // default: 2-sided
	flip := get("flip", "long")
	orient := form["orientation"]

	// Paper size: only honoured when "Change paper type" is ticked, else A4
	media := defaultPaper
	if form["change_paper"] == "on" {
		media = get("media", defaultPaper)
	}
	// Paper tray: only honoured when "Paper Tray" is ticked, else automatic
	tray := defaultTray
	if form["change_tray"] == "on" {
		tray = get("tray", defaultTray)
	}
	// What this printer can do decides which paper, tray, sides and colour
	// are accepted. If CUPS can't say, the fixed list of paper sizes applies.
	caps := getCaps(printer)
	paperOK := slices.Contains(paper, media)
	if caps.Known && len(caps.Paper) > 0 {
		paperOK = slices.Contains(caps.Paper, media)
	}
	trayKey := ""
	if slices.Contains(caps.Trays, tray) {
		trayKey = caps.trayKey
	}
	trayOK := tray == "auto" || tray == "manual" || trayKey != ""
	colour := form["color"] == "on" && caps.Color
	// Pages: all, or a custom range
	pageMode, pages, pagesProblem := get("page_mode", "all"), "", ""
	if pageMode == "custom" {
		pages = strings.TrimSpace(form["pages"])
	}
	pagesGiven := pages != ""
	if pagesGiven {
		pages, pagesProblem = normalizePages(pages)
	}

	bad := func(msg string) { fail(w, http.StatusBadRequest, msg) }
	switch {
	case (duplex != "on" && duplex != "off") || flips[flip] == "":
		bad("Invalid sides option")
		return
	case !paperOK:
		if caps.Known && len(caps.Paper) > 0 && safeRe.MatchString(media) {
			bad("This printer doesn't offer " + media + " paper")
		} else {
			bad("Invalid option")
		}
		return
	case !trayOK:
		bad("Invalid option")
		return
	case pageMode != "all" && pageMode != "custom":
		bad("Invalid page selection")
		return
	case pageMode == "custom" && !pagesGiven:
		bad("Enter the page numbers to print (example: 1-3,5)")
		return
	case pagesProblem != "":
		bad(pagesProblem)
		return
	case orient != "" && orient != "3" && orient != "4":
		bad("Invalid orientation")
		return
	}

	// a printer that can only print one side gets a one-sided job
	twoSided := duplex == "on" && (caps.Duplex || !caps.Known)
	sides := "one-sided"
	if twoSided {
		sides = flips[flip]
	}

	// Conversion and printing run as a background job. Fast jobs (the usual
	// case) still get their answer in this response; slow ones get a job id.
	j := newJob()
	handedOff = true
	jobsRunning.Add(1)
	go func() {
		defer jobsRunning.Done()
		defer release()
		j.finish(runPrint(j, u, printRequest{
			printer: printer, copies: copies, twoSided: twoSided, sides: sides,
			media: media, tray: tray, trayKey: trayKey, pages: pages, orient: orient,
			colour: colour, ip: clientIP(r), user: who.label(), userName: who.name,
		}))
	}()

	select {
	case <-j.done:
		_, code, body := j.snapshot()
		writeJSON(w, code, body)
	case <-time.After(syncWait):
		state, _, _ := j.snapshot()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "job": j.id,
			"state": state, "message": stateText[state]})
	}
}

// normalizePages validates a page list such as "5, 1-3" and returns it in the
// ascending, non-overlapping form CUPS expects ("1-3,5"), or a problem message.
func normalizePages(s string) (pages, problem string) {
	const syntax = "Invalid page range (example: 1-3,5)"
	if len(s) > 200 || !pagesRe.MatchString(s) {
		return "", syntax
	}
	type span struct{ from, to int }
	var spans []span
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		if !isRange {
			hi = lo
		}
		from, err1 := strconv.Atoi(lo)
		to, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || from > 99999 || to > 99999 {
			return "", syntax
		}
		if from < 1 || to < from {
			return "", "Page numbers start at 1 and ranges go low-high (example: 1-3,5)"
		}
		spans = append(spans, span{from, to})
	}
	sort.Slice(spans, func(a, b int) bool { return spans[a].from < spans[b].from })
	merged := spans[:1]
	for _, sp := range spans[1:] {
		if last := &merged[len(merged)-1]; sp.from <= last.to+1 {
			last.to = max(last.to, sp.to)
		} else {
			merged = append(merged, sp)
		}
	}
	parts := make([]string, len(merged))
	for i, sp := range merged {
		parts[i] = strconv.Itoa(sp.from)
		if sp.to > sp.from {
			parts[i] += "-" + strconv.Itoa(sp.to)
		}
	}
	return strings.Join(parts, ","), ""
}

// ------------------------------------------------------------------- jobs ---
// A job is one accepted print request. It outlives the HTTP request, so a
// dropped connection or proxy timeout never leaves the user guessing.
type job struct {
	id   string
	done chan struct{} // closed when the job has finished

	mu    sync.Mutex
	state string         // converting, sending, done, failed
	code  int            // HTTP status of the final answer
	body  map[string]any // final answer; nil while running
	ended time.Time
}

var (
	jobs        = map[string]*job{}
	jobsMu      sync.Mutex
	jobsRunning sync.WaitGroup
	stateText   = map[string]string{
		"converting": "Still working: getting the document ready…",
		"sending":    "Still working: sending the job to the printer…",
	}
)

func newJob() *job {
	id := make([]byte, 16)
	rand.Read(id)
	j := &job{id: hex.EncodeToString(id), done: make(chan struct{}), state: "sending"}

	jobsMu.Lock()
	defer jobsMu.Unlock()
	for id, old := range jobs { // forget jobs that finished long ago
		old.mu.Lock()
		expired := old.body != nil && time.Since(old.ended) > jobTTL
		old.mu.Unlock()
		if expired {
			delete(jobs, id)
		}
	}
	jobs[j.id] = j
	return j
}

func (j *job) setState(s string) {
	j.mu.Lock()
	j.state = s
	j.mu.Unlock()
}

func (j *job) finish(code int, body map[string]any) {
	j.mu.Lock()
	j.code, j.body, j.ended = code, body, time.Now()
	j.state = "done"
	if code != http.StatusOK {
		j.state = "failed"
	}
	j.mu.Unlock()
	close(j.done)
}

func (j *job) snapshot() (state string, code int, body map[string]any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state, j.code, j.body
}

// GET /api/job/{id}: the id is a 128-bit random value handed only to the
// (authenticated) submitter, so it doubles as the permission to read the job.
func handleJob(w http.ResponseWriter, r *http.Request) {
	jobsMu.Lock()
	j := jobs[r.PathValue("id")]
	jobsMu.Unlock()
	if j == nil {
		fail(w, http.StatusNotFound, "Unknown job (it may have expired, or the server restarted)")
		return
	}
	state, _, body := j.snapshot()
	out := map[string]any{"state": state}
	if body == nil {
		out["message"] = stateText[state]
	} else {
		maps.Copy(out, body)
	}
	writeJSON(w, http.StatusOK, out)
}

type printRequest struct {
	printer, sides, media string
	tray, trayKey         string // trayKey is the CUPS option the tray is a choice of, if known
	pages, orient         string
	copies                int
	twoSided, colour      bool
	ip                    string // where the request came from, for the audit log
	user, userName        string // whose job it is: the label put on it in CUPS, and the name
}

// countSelected says how many pages of a total-page document a normalised
// page list ("1-3,5", or "" for all) selects.
func countSelected(pages string, total int) int {
	if pages == "" {
		return total
	}
	n := 0
	for _, part := range strings.Split(pages, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		if !isRange {
			hi = lo
		}
		from, _ := strconv.Atoi(lo)
		to, _ := strconv.Atoi(hi)
		if to = min(to, total); from >= 1 && to >= from {
			n += to - from + 1
		}
	}
	return n
}

// clampPages cuts a normalised page list ("" = all) down to a document of
// total pages, always naming them, so CUPS prints no page that was not counted.
// A PDF can claim fewer pages than CUPS's filters find in it.
func clampPages(pages string, total int) string {
	if pages == "" {
		pages = "1-" + strconv.Itoa(total)
	}
	var keep []string
	for _, part := range strings.Split(pages, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		if !isRange {
			hi = lo
		}
		from, _ := strconv.Atoi(lo)
		to, _ := strconv.Atoi(hi)
		if to = min(to, total); from >= 1 && to >= from {
			keep = append(keep, strconv.Itoa(from)+"-"+strconv.Itoa(to))
		}
	}
	return strings.Join(keep, ",")
}

// runPrint makes sure the upload is prepared (converted if needed) and hands
// it to CUPS. It returns the HTTP status and JSON body of the final answer.
func runPrint(j *job, u *upload, p printRequest) (int, map[string]any) {
	answer := func(code int, msg string, detail ...string) (int, map[string]any) {
		body := map[string]any{"error": msg}
		if len(detail) > 0 && detail[0] != "" {
			body["detail"] = detail[0]
		}
		audit(p.ip, "print_failed", "user", p.userName, "printer", p.printer, "file", u.filename, "detail", msg)
		return code, body
	}
	failed := func(msg string, detail ...string) (int, map[string]any) {
		return answer(http.StatusInternalServerError, msg, detail...)
	}

	u.prepare()
	select {
	case <-u.ready:
	default:
		j.setState("converting")
		<-u.ready
		j.setState("sending")
	}
	if u.failMsg != "" {
		return failed(u.failMsg, u.failDetail)
	}
	target := u.printable

	// The page-count guard: refuse a job that would use too much paper.
	selected, sheets, ranges := 0, 0, p.pages
	if u.pages == 0 && maxSheets > 0 {
		return answer(http.StatusBadRequest, "Could not count the pages of that file, so it was not printed. Try saving it as a new PDF.")
	}
	if u.pages > 0 {
		if selected = countSelected(p.pages, u.pages); selected == 0 {
			return answer(http.StatusBadRequest, fmt.Sprintf("Those pages don't exist. The document has %d %s.",
				u.pages, map[bool]string{true: "page", false: "pages"}[u.pages == 1]))
		}
		sheets = selected
		if p.twoSided {
			sheets = (selected + 1) / 2
		}
		sheets *= p.copies
		if maxSheets > 0 && sheets > maxSheets {
			return answer(http.StatusBadRequest,
				fmt.Sprintf("That is %d sheets of paper. The limit for one job is %d.", sheets, maxSheets))
		}
		if u.isPDF() {
			ranges = clampPages(p.pages, u.pages)
		}
	}

	pick := func(cond bool, a, b string) string {
		if cond {
			return a
		}
		return b
	}
	title := unsafeRe.ReplaceAllString(u.filename, "_")
	if len(title) > 60 {
		title = title[:60]
	}
	cmd := []string{"-d", p.printer, "-n", strconv.Itoa(p.copies), "-t", title,
		"-o", "sides=" + p.sides, "-o", "print-color-mode=" + pick(p.colour, "color", "monochrome"),
		"-o", "media=" + p.media, "-o", "job-billing=" + p.user}

	trayNote := ""
	if p.trayKey != "" {
		cmd = append(cmd, "-o", p.trayKey+"="+p.tray)
	} else if p.tray == "manual" {
		key, val, found := manualTrayOption(p.printer)
		if !found {
			key, val = "media-source", "manual"
			trayNote = " (printer didn't list a manual tray; sent media-source=manual anyway)"
		}
		cmd = append(cmd, "-o", key+"="+val)
	}
	if ranges != "" {
		cmd = append(cmd, "-o", "page-ranges="+ranges)
	}
	if p.orient != "" {
		cmd = append(cmd, "-o", "orientation-requested="+p.orient)
	}
	if !u.isPDF() {
		cmd = append(cmd, "-o", "fit-to-page")
	}
	cmd = append(cmd, target)

	res, err := run(60*time.Second, "lp", cmd...)
	if err != nil {
		return failed("Print failed", err.Error())
	}
	if res.code != 0 {
		return failed("Print failed", strings.TrimSpace(res.stderr))
	}

	trayText := p.tray // a named tray, as the printer calls it
	if p.tray == "auto" || strings.EqualFold(p.tray, "manual") {
		trayText = strings.ToLower(p.tray) + " tray"
	}
	msg := strings.TrimSpace(res.stdout) + fmt.Sprintf(" [%d %s, %s, %s, %s, %s, %s]%s",
		p.copies, pick(p.copies == 1, "copy", "copies"), pick(p.twoSided, "2-sided", "1-sided"), p.media,
		pick(p.colour, "colour", "B&W"), trayText,
		pick(p.pages != "", "pages "+p.pages, "all pages"), trayNote)
	warning := ""
	switch info := getPrinterInfo(p.printer); {
	case info.Available:
	case info.Status == "Unknown":
		msg += fmt.Sprintf(" WARNING: couldn't confirm the printer is ready (%s). Job is queued.", info.Detail)
		warning = fmt.Sprintf("Couldn't confirm the printer is ready (%s). The job is waiting in the queue.", info.Detail)
	default:
		msg += fmt.Sprintf(" WARNING: printer looks offline (%s). Job is queued.", info.Detail)
		warning = fmt.Sprintf("The printer looks offline (%s). The job is waiting in the queue.", info.Detail)
	}
	// message is the one-line form for scripts; the fields beside it let the page word it itself
	body := map[string]any{"ok": true, "message": msg, "printer": p.printer, "title": u.filename,
		"copies": p.copies, "two_sided": p.twoSided, "media": p.media, "colour": p.colour,
		"tray": trayText, "pages": p.pages}
	if warning != "" {
		body["warning"] = warning
	}
	jobID := 0
	if m := requestIDRe.FindStringSubmatch(res.stdout); m != nil {
		jobID, _ = strconv.Atoi(m[1])
		body["job_id"] = jobID
	}
	if sheets > 0 {
		body["sheets"] = sheets
	}
	if jobID > 0 {
		addRecord(printRecord{ID: jobID, Printer: p.printer, User: p.user, File: u.filename, Pages: selected,
			Copies: p.copies, Sheets: sheets, TwoSided: p.twoSided, Media: p.media, Colour: p.colour,
			SentAt: time.Now().Format(time.RFC3339)})
	}
	audit(p.ip, "print", "user", p.userName, "printer", p.printer, "job", jobID, "file", u.filename, "pages", selected,
		"copies", p.copies, "sheets", sheets, "sides", p.sides, "colour", p.colour)
	return http.StatusOK, body
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func main() {
	hideEnviron()
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "0.0.0.0:40523"
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-healthcheck", "--healthcheck":
			os.Exit(healthcheck(addr))
		default:
			fmt.Fprintln(os.Stderr, "usage: webprint [-healthcheck]\n  with no arguments, runs the print server (settings come from the environment)\n  -healthcheck  ask the running server whether it and CUPS answer; exit 0 if so")
			os.Exit(2)
		}
	}
	if err := checkAccounts(accounts); err != nil {
		log.Fatal(err)
	}
	switch {
	case len(accounts) == 0:
		log.Print("warning: neither PRINT_USERS nor PRINT_PASSWORD is set; nobody can sign in")
	case accounts[0].name != "":
		names := make([]string, len(accounts))
		for i, a := range accounts {
			names[i] = a.name
		}
		log.Printf("users: %s", strings.Join(names, ", "))
	}

	loadRecords()
	loadSessions()
	// say in the log whether CUPS answers, now and whenever that changes
	go func() {
		for {
			cupsHealth()
			time.Sleep(30 * time.Second)
		}
	}()
	workDir = filepath.Join(os.TempDir(), "webprint-"+unsafeRe.ReplaceAllString(addr, "_"))
	os.RemoveAll(workDir)
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", handleIndex)
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /api/status", handleStatus)
	mux.HandleFunc("GET /api/job/{id}", handleJob)
	mux.HandleFunc("POST /api/login", handleLogin)
	mux.HandleFunc("POST /api/logout", handleLogout)
	mux.Handle("GET /assets/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=2592000")
		http.FileServerFS(assets).ServeHTTP(w, r)
	}))
	mux.HandleFunc("POST /api/queue", handleQueue)
	mux.HandleFunc("POST /api/cancel", handleCancel)
	mux.HandleFunc("POST /api/history", handleHistory)
	mux.HandleFunc("POST /api/preview", handlePreview)
	mux.HandleFunc("GET /api/preview/{token}", handlePreviewInfo)
	mux.HandleFunc("GET /api/preview/{token}/page/{n}", handlePreviewPage)
	mux.HandleFunc("POST /print", handlePrint)

	srv := &http.Server{Addr: addr, Handler: mux,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: readTimeout, IdleTimeout: 2 * time.Minute}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	go func() { // forget files kept for preview once they have gone unused
		for range time.Tick(time.Minute) {
			sweepUploads(false)
		}
	}()
	log.Printf("webprint listening on %s (max upload %d MB)", addr, maxMB)

	select {
	case err := <-serveErr:
		log.Fatal(err)
	case <-ctx.Done():
	}

	// Stop accepting requests, then let jobs already handed to us finish.
	shut, cancel := context.WithTimeout(context.Background(), syncWait+5*time.Second)
	defer cancel()
	srv.Shutdown(shut)
	finished := make(chan struct{})
	go func() { jobsRunning.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(convertTimeout + 70*time.Second):
		log.Print("shutting down with print jobs still running")
	}
	os.RemoveAll(workDir)
}

//go:embed page.html
var pageHTML string

// The web font (IBM Plex Sans, SIL Open Font License) served under /assets/.
//
//go:embed assets
var assets embed.FS
