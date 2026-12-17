package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNormalizePages(t *testing.T) {
	ok := map[string]string{
		"1":        "1",
		"1-3,5":    "1-3,5",
		"5,1-3":    "1-3,5", // sorted
		"1-3,2-6":  "1-6",   // overlap merged
		"1,2,3":    "1-3",   // neighbours merged
		"4-4":      "4",
		"10,2,7-8": "2,7-8,10",
	}
	for in, want := range ok {
		if got, problem := normalizePages(in); got != want || problem != "" {
			t.Errorf("normalizePages(%q) = %q, %q; want %q", in, got, problem, want)
		}
	}
	for _, in := range []string{"0", "5-2", "0-3", "1-", "a", "1,,2", "1-2-3", "123456789012345678901"} {
		if got, problem := normalizePages(in); problem == "" {
			t.Errorf("normalizePages(%q) = %q, want a problem", in, got)
		}
	}
}

func TestClassifyReasons(t *testing.T) {
	cases := []struct {
		in                string
		blocking, notices []string
	}{
		{"none", nil, nil},
		{"media-empty-error,media-needed", []string{"out of paper (media-empty-error)", "needs paper (media-needed)"}, nil},
		{"media-jam", []string{"paper jam (media-jam)"}, nil},
		{"offline-report", []string{"reported offline (offline-report)"}, nil},
		{"paused", []string{"reported offline (paused)"}, nil},
		{"toner-low-warning", nil, []string{"toner-low-warning"}},
		{"toner-low", nil, []string{"toner-low"}},
		{"media-empty-warning", nil, []string{"media-empty-warning"}},
		{"fuser-over-temp-error", []string{"printer error (fuser-over-temp-error)"}, nil},
		{"cover-open-error,toner-low-report", []string{"cover open (cover-open-error)"}, []string{"toner-low-report"}},
	}
	for _, c := range cases {
		b, n := classifyReasons(c.in)
		if !reflect.DeepEqual(b, c.blocking) || !reflect.DeepEqual(n, c.notices) {
			t.Errorf("classifyReasons(%q) = %v, %v; want %v, %v", c.in, b, n, c.blocking, c.notices)
		}
	}
}

func TestUSBPresent(t *testing.T) {
	old := usbSysfs
	defer func() { usbSysfs = old }()
	uri := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	brother := uri("usb://Brother/HL-L2320D%20series?serial=E73796A5N123456")
	device := func(root, name string, attrs map[string]string) {
		dir := filepath.Join(root, name)
		os.MkdirAll(dir, 0o755)
		for k, v := range attrs {
			os.WriteFile(filepath.Join(dir, k), []byte(v+"\n"), 0o644)
		}
	}

	usbSysfs = filepath.Join(t.TempDir(), "missing")
	if got := usbPresent(brother); got != reachUnknown {
		t.Errorf("no sysfs: got %v, want unknown", got)
	}

	usbSysfs = t.TempDir() // only a root hub and a keyboard: printer is off or unplugged
	device(usbSysfs, "usb1", map[string]string{"idVendor": "1d6b", "manufacturer": "Linux xhci-hcd", "product": "xHCI Host Controller", "serial": "0000:00:14.0"})
	device(usbSysfs, "1-2", map[string]string{"idVendor": "046d", "manufacturer": "Logitech", "product": "USB Keyboard"})
	device(usbSysfs, "1-2:1.0", map[string]string{"bInterfaceClass": "03"})
	if got := usbPresent(brother); got != reachDown {
		t.Errorf("printer absent: got %v, want down", got)
	}

	device(usbSysfs, "1-4", map[string]string{"idVendor": "04f9", "manufacturer": "Brother", "product": "HL-L2320D series", "serial": "E73796A5N123456"})
	if got := usbPresent(brother); got != reachUp {
		t.Errorf("serial match: got %v, want up", got)
	}
	if got := usbPresent(uri("usb://Brother/HL-L2320D%20series")); got != reachUp {
		t.Errorf("model match without serial: got %v, want up", got)
	}
	if got := usbPresent(uri("usb://HP/LaserJet%201020?serial=XYZ")); got != reachDown {
		t.Errorf("different printer: got %v, want down", got)
	}
}

// Output captured from CUPS 2.4 (lpstat -l -W not-completed -o, and lpq -P).
func TestParseQueue(t *testing.T) {
	lpstat := "Office_Laser-1          root              1024   Wed Dec 16 06:17:19 2026\n" +
		"\tAlerts: none\n\tqueued for Office_Laser\n" +
		"Office_Laser-2          root              1024   Wed Dec 16 06:17:19 2026\n" +
		"\tStatus: Waiting for printer to become available.\n\tAlerts: job-printing\n\tqueued for Office_Laser\n" +
		"Office_Laser-4          appuser          46080   Wed Dec 16 06:21:15 2026\n\tAlerts: none\n"
	lpq := "Office_Laser is not ready\n" +
		"Rank    Owner   Job     File(s)                         Total Size\n" +
		"active  root    2       holiday photo.png               1024 bytes\n" +
		"1st     root    1       Rental_agreement_2027.pdf       1024 bytes\n"

	jobs := parseQueue(lpstat, lpq)
	if len(jobs) != 3 {
		t.Fatalf("got %d jobs, want 3: %+v", len(jobs), jobs)
	}
	// queue order comes from lpq; a job lpq did not list goes last
	if jobs[0].ID != 2 || jobs[0].Rank != "active" || jobs[0].Title != "holiday photo.png" ||
		jobs[0].Status != "Waiting for printer to become available." {
		t.Errorf("first job wrong: %+v", jobs[0])
	}
	if jobs[1].ID != 1 || jobs[1].Rank != "1st" || jobs[1].Title != "Rental_agreement_2027.pdf" || jobs[1].SizeKB != 1 {
		t.Errorf("second job wrong: %+v", jobs[1])
	}
	if jobs[2].ID != 4 || jobs[2].Owner != "appuser" || jobs[2].SizeKB != 45 || jobs[2].Title != "" || jobs[2].SentAt == "" {
		t.Errorf("third job wrong: %+v", jobs[2])
	}

	// without lpq (cups-bsd not installed) the jobs are still listed
	if jobs := parseQueue(lpstat, ""); len(jobs) != 3 || jobs[0].ID != 1 || jobs[0].Title != "" {
		t.Errorf("lpstat only: %+v", jobs)
	}
	if jobs := parseQueue("", "Office_Laser is ready\nno entries\n"); len(jobs) != 0 {
		t.Errorf("empty queue: %+v", jobs)
	}
}

// Output captured from CUPS 2.4 (lpoptions -p <printer> -l) for a sample
// laser printer driver, plus its printer-type attribute.
func TestParseCaps(t *testing.T) {
	list := "PageSize/Media Size: *Letter Legal Executive A4 A5 EnvDL Custom.WIDTHxHEIGHT\n" +
		"Resolution/Resolution: 150dpi *300dpi 600dpi\n" +
		"InputSlot/Media Source: *Default Tray1 Tray2 Manual\n" +
		"Duplex/2-Sided Printing: *None DuplexNoTumble DuplexTumble\n"
	c := parseCaps(list, 0x3044|0x10) // black-and-white, with a duplexer
	want := printerCaps{Known: true, Paper: []string{"Letter", "Legal", "Executive", "A4", "A5", "EnvDL"},
		PaperDefault: "Letter", Duplex: true, Color: false, Trays: []string{"Tray1", "Tray2", "Manual"}, trayKey: "InputSlot"}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("got  %+v\nwant %+v", c, want)
	}
	if c := parseCaps(list, 0x3044|0x8); !c.Color || c.Duplex {
		t.Errorf("colour printer without duplexer: %+v", c)
	}
	// a raw queue: lpoptions prints an error and no options
	if c := parseCaps("", 4); c.Known || len(c.Paper) != 0 || c.Duplex || c.Color {
		t.Errorf("no option list should mean unknown: %+v", c)
	}
}

func TestCountSelected(t *testing.T) {
	for _, c := range []struct {
		pages       string
		total, want int
	}{{"", 6, 6}, {"1-3,5", 6, 4}, {"2-4,9", 6, 3}, {"9-12", 6, 0}, {"4-20", 6, 3}, {"6", 6, 1}, {"7", 6, 0}} {
		if got := countSelected(c.pages, c.total); got != c.want {
			t.Errorf("countSelected(%q, %d) = %d, want %d", c.pages, c.total, got, c.want)
		}
	}
}

func TestThrottle(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	ip := "198.51.100.7"
	defer noteSuccess(ip)
	for i := 1; i < maxFails; i++ {
		if noteFailure(ip, now) || lockedFor(ip, now) != 0 {
			t.Fatalf("locked after only %d wrong passwords", i)
		}
	}
	if !noteFailure(ip, now) || lockedFor(ip, now) != lockFor {
		t.Fatalf("wrong password number %d should lock for %s", maxFails, lockFor)
	}
	if lockedFor("198.51.100.8", now) != 0 {
		t.Error("another client must not be locked")
	}
	if lockedFor(ip, now.Add(lockFor+time.Second)) != 0 {
		t.Error("the lock should end")
	}
	// failures spread wider than the window never add up
	other := "198.51.100.9"
	defer noteSuccess(other)
	for i := 0; i < 3*maxFails; i++ {
		if noteFailure(other, now.Add(time.Duration(i)*(failWindow/2+time.Minute))) {
			t.Fatal("slow failures should not lock")
		}
	}
	// a right password clears the count
	noteFailure("198.51.100.10", now)
	noteSuccess("198.51.100.10")
	if _, counted := fails["198.51.100.10"]; counted {
		t.Error("success should forget earlier failures")
	}
}

func TestClientIP(t *testing.T) {
	req := func(remote, cf string) string {
		r := httptest.NewRequest("POST", "/print", nil)
		r.RemoteAddr = remote
		if cf != "" {
			r.Header.Set("CF-Connecting-IP", cf)
		}
		return clientIP(r)
	}
	if got := req("127.0.0.1:5000", "203.0.113.9"); got != "203.0.113.9" {
		t.Errorf("header from a trusted proxy should be used, got %s", got)
	}
	if got := req("192.168.1.50:5000", "203.0.113.9"); got != "192.168.1.50" {
		t.Errorf("header from an untrusted peer must be ignored, got %s", got)
	}
	if got := req("172.18.0.1:5000", ""); got != "172.18.0.1" {
		t.Errorf("no header: the peer itself, got %s", got)
	}
}

// An IPP Get-Jobs response with two jobs, built by hand.
func TestParseIPPJobs(t *testing.T) {
	var b bytes.Buffer
	attr := func(tag byte, name string, value []byte) {
		b.WriteByte(tag)
		binary.Write(&b, binary.BigEndian, uint16(len(name)))
		b.WriteString(name)
		binary.Write(&b, binary.BigEndian, uint16(len(value)))
		b.Write(value)
	}
	num := func(n int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(n)) }
	b.Write([]byte{2, 0, 0, 0, 0, 0, 0, 1}) // version, status ok, request id
	b.WriteByte(ippTagOperation)
	attr(ippTagCharset, "attributes-charset", []byte("utf-8"))
	b.WriteByte(0x02) // job group
	attr(ippTagInteger, "job-id", num(41))
	attr(ippTagName, "job-name", []byte("letter.pdf"))
	attr(ippTagEnum, "job-state", num(jobProcessing))
	attr(ippTagKeyword, "job-state-reasons", []byte("job-printing"))
	attr(ippTagName, "job-originating-user-name", []byte("appuser"))
	attr(0x41, "job-billing", []byte("Asha")) // text
	attr(ippTagInteger, "job-k-octets", num(45))
	attr(ippTagInteger, "time-at-creation", num(1797400000))
	b.WriteByte(0x02)
	attr(ippTagInteger, "job-id", num(40))
	attr(ippTagEnum, "job-state", num(jobAborted))
	attr(ippTagKeyword, "job-state-reasons", []byte("aborted-by-system"))
	attr(ippTagKeyword, "", []byte("document-format-error")) // second value of the same attribute
	attr(ippTagInteger, "time-at-completed", num(1797400060))
	b.WriteByte(ippTagEnd)

	status, groups, err := parseIPP(b.Bytes())
	if err != nil || status != 0 || len(groups) != 3 {
		t.Fatalf("status %d, %d groups, err %v", status, len(groups), err)
	}
	first, second := jobFromIPP(groups[1]), jobFromIPP(groups[2])
	if first.ID != 41 || first.Title != "letter.pdf" || first.State != "printing" || first.Owner != "appuser" || first.User != "Asha" ||
		first.SizeKB != 45 || first.SentAt == "" {
		t.Errorf("first job: %+v", first)
	}
	// a job CUPS withholds the name and owner of, which failed
	if second.ID != 40 || second.State != "failed" || second.Status != "aborted-by-system, document-format-error" ||
		second.Title != "" || second.EndedAt == "" {
		t.Errorf("second job: %+v", second)
	}
	if _, _, err := parseIPP(b.Bytes()[:b.Len()-3]); err == nil {
		t.Error("a cut-off response should be an error")
	}
}

func TestSessions(t *testing.T) {
	old := accounts
	accounts = []account{{"Asha", "first-password"}, {"Ravi", "second-password"}}
	defer func() { accounts = old }()
	asha, ravi := &accounts[0], &accounts[1]
	who := func(cookie string) *account {
		r := httptest.NewRequest("POST", "/api/queue", nil)
		if cookie != "" {
			r.Header.Set("Cookie", sessionCookie+"="+cookie)
		}
		return sessionAccount(r)
	}
	good := newSession(asha, time.Hour)
	if who(good) != asha || who(newSession(ravi, time.Hour)) != ravi {
		t.Error("a fresh session should identify its user")
	}
	if who("") != nil || who("garbage") != nil || who(good+"0") != nil || who("9999999999.41.deadbeef") != nil {
		t.Error("a missing, malformed or forged cookie must not be valid")
	}
	parts := strings.Split(good, ".")
	// Asha's signature under Ravi's name, and an expiry moved later, must both fail
	if who(parts[0]+"."+hex.EncodeToString([]byte("Ravi"))+"."+parts[2]) != nil {
		t.Error("a session must not be usable under another name")
	}
	later := strconv.FormatInt(time.Now().Add(48*time.Hour).Unix(), 10)
	if who(later+"."+parts[1]+"."+parts[2]) != nil {
		t.Error("a session with a changed expiry must not be valid")
	}
	past := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10) + "." + parts[1]
	if who(past+"."+asha.sign(past)) != nil {
		t.Error("an expired session must not be valid, even correctly signed")
	}
	// changing a password ends that user's sessions only
	theirs := newSession(ravi, time.Hour)
	asha.password = "changed"
	if who(good) != nil || who(theirs) != ravi {
		t.Error("a password change should end that user's sessions and nobody else's")
	}
}

func TestAccounts(t *testing.T) {
	list := loadAccounts(" Asha:first:pass , Ravi:second ,broken,:nopass,Empty: ", "ignored")
	want := []account{{"Asha", "first:pass"}, {"Ravi", "second"}}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("got %+v, want %+v", list, want)
	}
	if single := loadAccounts("", "only"); len(single) != 1 || single[0].name != "" || single[0].label() != "webprint" {
		t.Errorf("PRINT_PASSWORD alone should give one unnamed account: %+v", single)
	}
	if len(loadAccounts("", "")) != 0 {
		t.Error("nothing configured should mean no accounts")
	}
	for _, bad := range [][]account{
		{{"Asha", "same"}, {"Ravi", "same"}},       // the password tells users apart
		{{"Asha", "a"}, {"asha", "b"}},             // same name
		{{"Asha Rao", "a"}},                        // a space in the name
		{{"ThisNameIsFarTooLongToBeAllowed", "a"}}, // too long
	} {
		if checkAccounts(bad) == nil {
			t.Errorf("checkAccounts(%+v) should fail", bad)
		}
	}
	if err := checkAccounts(want); err != nil {
		t.Errorf("a good list failed: %v", err)
	}

	old := accounts
	accounts = want
	defer func() { accounts = old }()
	if a := findAccount("second"); a == nil || a.name != "Ravi" {
		t.Errorf("findAccount(second) = %+v", a)
	}
	if findAccount("") != nil || findAccount("nope") != nil || findAccount("first") != nil {
		t.Error("a wrong, empty or partial password must match nobody")
	}
}

func TestSameSite(t *testing.T) {
	req := func(headers ...string) bool {
		r := httptest.NewRequest("POST", "http://print.example.com/api/cancel", nil)
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		return sameSite(r)
	}
	if !req() || !req("Sec-Fetch-Site", "same-origin") || !req("Origin", "https://print.example.com") {
		t.Error("requests from the site's own pages (or from scripts) should pass")
	}
	if req("Sec-Fetch-Site", "cross-site") || req("Sec-Fetch-Site", "same-site") || req("Origin", "https://evil.example") {
		t.Error("requests from other sites must be refused")
	}
}

// The queue is about who is waiting: document names and CUPS owners never
// leave the server.
func TestQueueJobJSONHidesTitles(t *testing.T) {
	b, _ := json.Marshal(queueJob{ID: 7, Title: "secret-salary.pdf", Owner: "appuser", User: "Asha", Sheets: 3})
	if strings.Contains(string(b), "secret") || strings.Contains(string(b), "appuser") || !strings.Contains(string(b), `"user":"Asha"`) {
		t.Errorf("unexpected JSON: %s", b)
	}
}

func TestPrintRecords(t *testing.T) {
	oldRecords, oldPath := records, historyPath
	defer func() { records, historyPath = oldRecords, oldPath }()
	records, historyPath = nil, filepath.Join(t.TempDir(), "history.json")

	sent := time.Now().Format(time.RFC3339)
	addRecord(printRecord{ID: 7, Printer: "Laser", User: "Asha", File: "old.pdf", SentAt: "2026-01-01T10:00:00Z"})
	addRecord(printRecord{ID: 8, Printer: "Laser", User: "Ravi", File: "letter.pdf", Sheets: 3, SentAt: sent})
	addRecord(printRecord{ID: 7, Printer: "Laser", User: "Ravi", File: "new.pdf", SentAt: sent}) // CUPS reused number 7

	if rec, ok := findRecord("Laser", 7); !ok || rec.File != "new.pdf" {
		t.Errorf("findRecord should return the newest record of a job number: %+v", rec)
	}
	if _, ok := findRecord("Other", 7); ok {
		t.Error("a job number on another printer is another job")
	}
	recordsMu.Lock()
	rec, _ := records[1], 0
	if !settleRecord(rec, "printed", sent) || settleRecord(rec, "printed", sent) {
		t.Error("settling should report a change the first time only")
	}
	saveRecords()
	recordsMu.Unlock()

	// what was written comes back after a restart
	records = nil
	loadRecords()
	if len(records) != 3 || records[1].State != "printed" || records[1].Sheets != 3 || records[2].File != "new.pdf" {
		t.Errorf("history did not survive a reload: %+v", records)
	}
	// a record only matches a CUPS job created around the same time
	if !sameJob(sent, sent) || sameJob("2026-01-01T10:00:00Z", sent) || !sameJob(sent, "") {
		t.Error("sameJob: same moment should match, months apart should not, unknown time should")
	}
}

func TestPasswordLength(t *testing.T) {
	old := accounts
	defer func() { accounts = old }()
	accounts = []account{{"Asha", "first-password"}}
	defer noteSuccess("192.0.2.1") // httptest's client address

	if err := checkAccounts([]account{{"Asha", strings.Repeat("x", maxPassword+1)}}); err == nil {
		t.Error("a configured password longer than the limit should stop the server from starting")
	}
	// a megabyte of text is refused outright and is not counted as a guess
	for i := 0; i < maxFails+2; i++ {
		form := url.Values{"password": {strings.Repeat("x", maxPassword+1)}}
		r := httptest.NewRequest("POST", "/api/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handleLogin(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("over-long password: got HTTP %d, want 400", w.Code)
		}
	}
	big := httptest.NewRequest("POST", "/api/login", strings.NewReader("password="+strings.Repeat("x", 1<<20)))
	big.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	handleLogin(w, big)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("1 MB password: got HTTP %d, want 413", w.Code)
	}
	ok := httptest.NewRequest("POST", "/api/login", strings.NewReader("password=first-password"))
	ok.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	handleLogin(w, ok)
	if w.Code != http.StatusOK {
		t.Errorf("the right password after those: got HTTP %d, want 200 (they must not lock the client out)", w.Code)
	}
}

func TestHealthcheckCommand(t *testing.T) {
	state := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("asked for %s", r.URL.Path)
		}
		if state == http.StatusOK {
			writeJSON(w, state, map[string]any{"ok": true, "cups": true, "printers": 2})
		} else {
			writeJSON(w, state, map[string]any{"ok": false, "error": "CUPS is not reachable: gone"})
		}
	}))
	addr := srv.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	if code := healthcheck(addr); code != 0 {
		t.Errorf("healthy server: exit %d, want 0", code)
	}
	if code := healthcheck("0.0.0.0:" + port); code != 0 { // listening on every address: ask this machine
		t.Errorf("0.0.0.0 should be asked as 127.0.0.1: exit %d", code)
	}
	state = http.StatusServiceUnavailable
	if code := healthcheck(addr); code != 1 {
		t.Errorf("CUPS down: exit %d, want 1", code)
	}
	srv.Close()
	if code := healthcheck(addr); code != 1 {
		t.Errorf("server gone: exit %d, want 1", code)
	}
	if code := healthcheck("nonsense"); code != 1 {
		t.Errorf("bad LISTEN_ADDR: exit %d, want 1", code)
	}
}
