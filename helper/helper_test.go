package main

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// request builds what a print system sends: header, attributes, document.
func request(op uint16, fill func(w *ippWriter), doc string) []byte {
	w := &ippWriter{}
	w.b.Write([]byte{2, 0})
	binary.Write(&w.b, binary.BigEndian, op)
	binary.Write(&w.b, binary.BigEndian, uint32(7))
	w.group(tagOperation)
	w.add(tagCharset, "attributes-charset", "utf-8")
	w.add(tagLanguage, "attributes-natural-language", "en")
	if fill != nil {
		fill(w)
	}
	return append(w.bytes(), doc...)
}

func TestIPPRoundTrip(t *testing.T) {
	a5 := paper{"A5", "iso_a5_148x210mm", 14800, 21000}
	data := request(opPrintJob, func(w *ippWriter) {
		w.add(tagName, "job-name", "Report")
		w.group(tagJob)
		w.add(tagInteger, "copies", 3)
		w.add(tagKeyword, "sides", "two-sided-short-edge")
		w.add(tagBegCol, "media-col", mediaCol(a5))
		w.add(tagRange, "page-ranges", ippRange{2, 3}, ippRange{5, 5})
		w.add(tagBoolean, "fit", true)
		w.add(tagKeyword, "several", "a", "b", "c")
	}, "%PDF-1.4 the document")
	r := bufio.NewReader(bytes.NewReader(data))
	m, err := readIPP(r, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(r)
	if m.code != opPrintJob || m.id != 7 || m.str("job-name") != "Report" || m.num("copies", 1) != 3 ||
		strings.Join(m.strs("several"), "") != "abc" || string(rest) != "%PDF-1.4 the document" {
		t.Fatalf("message did not survive: %+v, rest %q", m, rest)
	}
	p := remotePrinter{Name: "X"}
	p.Caps.Known, p.Caps.Duplex, p.Caps.Paper = true, true, []string{"A4", "A5"}
	o := readOpts(p, m)
	if o.copies != 3 || o.sides != "two-sided-short-edge" || o.media != "A5" || o.pages != "2-3,5" || o.colour {
		t.Errorf("options read wrongly: %+v", o)
	}
	// a printer that cannot print two-sided or in colour is never asked to
	p.Caps.Duplex = false
	if o := readOpts(p, m); o.sides != "one-sided" {
		t.Errorf("one-sided printer got %q", o.sides)
	}
	// too much, or nonsense, is refused instead of read forever
	if _, err := readIPP(bufio.NewReader(bytes.NewReader(data)), 40); err == nil {
		t.Error("a request over the size limit should be refused")
	}
	for cut := 1; cut < len(data)-21; cut += 7 {
		readIPP(bufio.NewReader(bytes.NewReader(data[:cut])), 1<<20) // must not panic
	}
}

func testHelper(t *testing.T) *helper {
	p := remotePrinter{Name: "Laser"}
	p.Caps.Known, p.Caps.Duplex, p.Caps.Paper, p.Caps.PaperDefault = true, true, []string{"Letter", "A4"}, "Letter"
	t.Setenv("WEBPRINT_HELPER_DIR", t.TempDir())
	h, err := newHelper(config{Server: "http://127.0.0.1:1", Printers: []remotePrinter{p}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(h.spool) })
	return h
}

func send(h *helper, path string, body []byte, edit func(r *http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://127.0.0.1:6310"+path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/ipp")
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	h.routes().ServeHTTP(w, r)
	return w
}

func TestPrinterDescription(t *testing.T) {
	h := testHelper(t)
	w := send(h, "/printers/Laser", request(opGetPrinter, nil, ""), nil)
	m, err := readIPP(bufio.NewReader(w.Body), 4<<20)
	if err != nil || m.code != stOK {
		t.Fatalf("no description: %v %+v", err, m)
	}
	if m.str("media-default") != "na_letter_8.5x11in" || m.str("sides-default") != "two-sided-long-edge" ||
		!contains(m.strs("document-format-supported"), "application/pdf") || !contains(m.strs("ipp-versions-supported"), "2.0") {
		t.Errorf("description is missing basics: media %q sides %q formats %v", m.str("media-default"), m.str("sides-default"), m.strs("document-format-supported"))
	}
	if a := m.get("media-col-database"); a == nil || len(a.vals) != 2 {
		t.Errorf("media-col-database should list both paper sizes: %+v", a)
	}
	// only what was asked for
	w = send(h, "/printers/Laser", request(opGetPrinter, func(w *ippWriter) {
		w.add(tagKeyword, "requested-attributes", "printer-state", "media-default")
	}, ""), nil)
	m, _ = readIPP(bufio.NewReader(w.Body), 1<<20)
	if m.get("printer-state") == nil || m.get("media-default") == nil || m.get("sides-default") != nil {
		t.Error("requested-attributes was not honoured")
	}
	if w := send(h, "/printers/Nope", request(opGetPrinter, nil, ""), nil); w.Code != 200 {
		t.Errorf("unknown printer: HTTP %d", w.Code)
	} else if m, _ := readIPP(bufio.NewReader(w.Body), 1<<20); m.code != stNotFound {
		t.Errorf("unknown printer: IPP status %#x, want not-found", m.code)
	}
}

// Only this computer's print system may use the helper: not a web page, and
// not a name that merely points at this computer.
func TestOnlyLocalPrintRequests(t *testing.T) {
	h := testHelper(t)
	body := request(opGetPrinter, nil, "")
	cases := map[string]func(r *http.Request){
		"a form a web page can post":      func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		"no content type":                 func(r *http.Request) { r.Header.Del("Content-Type") },
		"sent by a web page":              func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"another name for this computer":  func(r *http.Request) { r.Host = "evil.example:6310" },
		"an address on the local network": func(r *http.Request) { r.Host = "192.168.1.20:6310" },
	}
	for name, edit := range cases {
		if w := send(h, "/printers/Laser", body, edit); w.Code != http.StatusForbidden {
			t.Errorf("%s: HTTP %d, want 403", name, w.Code)
		}
	}
	for _, host := range []string{"localhost:6310", "127.0.0.1:6310", "[::1]:6310"} {
		if w := send(h, "/printers/Laser", body, func(r *http.Request) { r.Host = host }); w.Code != http.StatusOK {
			t.Errorf("%s should be let in: HTTP %d", host, w.Code)
		}
	}
	// the status page gives away no password
	h.cfg.Password = "sekrit-password"
	r := httptest.NewRequest("GET", "http://127.0.0.1:6310/", nil)
	w := httptest.NewRecorder()
	h.routes().ServeHTTP(w, r)
	if w.Code != 200 || strings.Contains(w.Body.String(), "sekrit") {
		t.Errorf("status page: HTTP %d, body %s", w.Code, w.Body.String())
	}
}

func TestFileName(t *testing.T) {
	for in, want := range map[string]string{
		"Report":                       "Report.pdf",
		"report.PDF":                   "report.pdf",
		"../../etc/passwd":             ".. .. etc passwd.pdf",
		"a\x00b\tc":                    "a b c.pdf",
		"":                             "Document.pdf",
		"...":                          "Document.pdf",
		strings.Repeat("x", 300):       strings.Repeat("x", 120) + ".pdf",
		`Untitled: "draft" <2>|final?`: "Untitled draft 2 final.pdf",
	} {
		if got := fileName(in, "pdf"); got != want {
			t.Errorf("fileName(%q) = %q, want %q", in, got, want)
		}
	}
}

// rasterPage packs rows of pixels the way a print system does.
func rasterPage(width, height, bitsPerPixel, space int, rows [][]byte) []byte {
	head := make([]byte, rasterHeaderSize)
	copy(head, "PwgRaster")
	put := func(at, v int) { binary.BigEndian.PutUint32(head[at:], uint32(v)) }
	put(276, 300)
	put(280, 300)
	put(372, width)
	put(376, height)
	put(384, 8)
	put(388, bitsPerPixel)
	put(392, width*bitsPerPixel/8)
	put(400, space)
	out := head
	for _, row := range rows { // each row once, as literal pixels
		unit := bitsPerPixel / 8
		out = append(out, 0, byte(257-len(row)/unit))
		out = append(out, row...)
	}
	return out
}

func TestRasterToPDF(t *testing.T) {
	grey := [][]byte{{0, 50, 100, 255}, {255, 255, 255, 255}, {9, 8, 7, 6}}
	rgb := [][]byte{{255, 0, 0, 0, 255, 0}, {0, 0, 255, 255, 255, 255}}
	in := append([]byte(rasterSync), rasterPage(4, 3, 8, 18, grey)...)
	in = append(in, rasterPage(2, 2, 24, 19, rgb)...)
	// a repeated line and a repeated pixel: line twice, each "200" four times
	packed := rasterPage(4, 2, 8, 18, nil)
	packed = append(packed, 1, 3, 200)
	in = append(in, packed...)

	var out bytes.Buffer
	pages, err := rasterToPDF(bytes.NewReader(in), &out)
	if err != nil || pages != 3 {
		t.Fatalf("pages %d, err %v", pages, err)
	}
	pdf := out.Bytes()
	// every object is where the table at the end says it is
	xref := regexp.MustCompile(`startxref\n(\d+)`).FindSubmatch(pdf)
	if xref == nil {
		t.Fatal("no startxref")
	}
	at, _ := strconv.Atoi(string(xref[1]))
	lines := strings.Split(string(pdf[at:]), "\n")
	for n := 1; n < 3+4*pages; n++ {
		off, _ := strconv.Atoi(strings.Fields(lines[2+n])[0])
		if want := fmt.Sprintf("%d 0 obj", n); !bytes.HasPrefix(pdf[off:], []byte(want)) {
			t.Errorf("object %d is not at offset %d", n, off)
		}
	}
	// and the pixels come back out unchanged
	streams := regexp.MustCompile(`(?s)/FlateDecode /Length \d+ 0 R >>\nstream\n(.*?)\nendstream`).FindAllSubmatch(pdf, -1)
	want := [][]byte{bytes.Join(grey, nil), bytes.Join(rgb, nil), bytes.Repeat([]byte{200}, 8)}
	if len(streams) != 3 {
		t.Fatalf("%d images, want 3", len(streams))
	}
	for i, s := range streams {
		zr, err := zlib.NewReader(bytes.NewReader(s[1]))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(zr)
		if !bytes.Equal(got, want[i]) {
			t.Errorf("page %d pixels: got %v, want %v", i+1, got, want[i])
		}
	}
	if !bytes.Contains(pdf, []byte("/MediaBox [0 0 0.96 0.72]")) || !bytes.Contains(pdf, []byte("/DeviceRGB")) {
		t.Error("page size or colour space missing")
	}
	// damaged input is refused, not read past its end
	for cut := 0; cut < len(in)-1; cut += 97 {
		if _, err := rasterToPDF(bytes.NewReader(in[:cut]), io.Discard); err == nil && cut < 4+rasterHeaderSize {
			t.Errorf("a file cut at %d bytes should be refused", cut)
		}
	}
}

// With WEBPRINT_TEST_RASTER set to "in.pwg=out.pdf,..." this converts real
// files made by a print system, for comparing against the original by eye or
// by tool.
func TestRasterFiles(t *testing.T) {
	list := os.Getenv("WEBPRINT_TEST_RASTER")
	if list == "" {
		t.Skip("no files given")
	}
	for _, pair := range strings.Split(list, ",") {
		from, to, _ := strings.Cut(pair, "=")
		in, err := os.Open(from)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := os.Create(to)
		pages, err := rasterToPDF(in, out)
		out.Close()
		in.Close()
		if err != nil {
			t.Fatalf("%s: %v", from, err)
		}
		t.Logf("%s: %d pages", from, pages)
	}
}

func jobState(t *testing.T, h *helper, id int) (int, string) {
	w := send(h, "/printers/Laser", request(opGetJobAttrs, func(w *ippWriter) { w.add(tagInteger, "job-id", id) }, ""), nil)
	m, err := readIPP(bufio.NewReader(w.Body), 1<<20)
	if err != nil || m.code != stOK {
		t.Fatalf("job %d not found: %v", id, err)
	}
	return m.num("job-state", 0), m.str("job-state-message")
}

func waitState(t *testing.T, h *helper, id int) (int, string) {
	for i := 0; i < 400; i++ {
		if s, msg := jobState(t, h, id); s >= jobCanceled {
			return s, msg
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("job %d never finished", id)
	return 0, ""
}

// The whole path with a stand-in print server: what is sent, and how each
// kind of answer ends the local job.
func TestForwarding(t *testing.T) {
	var uploads, polls atomic.Int32
	mode := "ok"
	var got map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/job/") {
			if polls.Add(1) < 2 {
				fmt.Fprint(w, `{"state":"sending"}`)
			} else {
				fmt.Fprint(w, `{"state":"done","ok":true,"job_id":78,"sheets":2}`)
			}
			return
		}
		uploads.Add(1)
		r.ParseMultipartForm(1 << 20)
		got = map[string]string{}
		for k, v := range r.MultipartForm.Value {
			got[k] = v[0]
		}
		if f := r.MultipartForm.File["file"]; len(f) == 1 {
			got["file"] = f[0].Filename
		}
		switch mode {
		case "ok":
			fmt.Fprint(w, `{"ok":true,"job_id":77,"sheets":3}`)
		case "slow":
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"ok":true,"job":"abc123","state":"converting"}`)
		case "limit":
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"That is 120 sheets of paper. The limit for one job is 40."}`)
		case "password":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"Wrong password"}`)
		}
	}))
	defer server.Close()
	h := testHelper(t)
	h.cfg.Server, h.cfg.Password = server.URL, "first-password"
	print := func(name string) int {
		w := send(h, "/printers/Laser", request(opPrintJob, func(w *ippWriter) {
			w.add(tagName, "job-name", name)
			w.group(tagJob)
			w.add(tagInteger, "copies", 2)
			w.add(tagKeyword, "sides", "two-sided-short-edge")
			w.add(tagKeyword, "media", "iso_a4_210x297mm")
		}, "%PDF-1.4\n..."), nil)
		m, err := readIPP(bufio.NewReader(w.Body), 1<<20)
		if err != nil || m.code != stOK || m.num("job-id", 0) == 0 {
			t.Fatalf("print not accepted: %v %+v", err, m)
		}
		return m.num("job-id", 0)
	}

	if s, msg := waitState(t, h, print("Report")); s != jobCompleted || !strings.Contains(msg, "job 77") {
		t.Errorf("accepted job: state %d, %q", s, msg)
	}
	want := map[string]string{"password": "first-password", "printer": "Laser", "copies": "2", "duplex": "on", "flip": "short",
		"color": "off", "change_paper": "on", "media": "A4", "file": "Report.pdf"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("sent %s=%q, want %q", k, got[k], v)
		}
	}
	mode = "slow"
	if s, msg := waitState(t, h, print("Slow")); s != jobCompleted || !strings.Contains(msg, "job 78") {
		t.Errorf("job the server took its time over: state %d, %q", s, msg)
	}
	mode = "limit"
	if s, msg := waitState(t, h, print("Big")); s != jobAborted || !strings.Contains(msg, "limit for one job is 40") {
		t.Errorf("refused job: state %d, %q", s, msg)
	}
	// a refused password is not sent a second time, so the server does not lock this address out
	mode = "password"
	before := uploads.Load()
	for _, name := range []string{"One", "Two", "Three"} {
		if s, msg := waitState(t, h, print(name)); s != jobAborted || !strings.Contains(msg, "setup") {
			t.Errorf("wrong password: state %d, %q", s, msg)
		}
	}
	if n := uploads.Load() - before; n != 1 {
		t.Errorf("the refused password was sent %d times, want 1", n)
	}
}

func TestCancelBeforeSending(t *testing.T) {
	h := testHelper(t)
	w := send(h, "/printers/Laser", request(opCreateJob, func(w *ippWriter) { w.add(tagName, "job-name", "Held") }, ""), nil)
	m, _ := readIPP(bufio.NewReader(w.Body), 1<<20)
	id := m.num("job-id", 0)
	if s, _ := jobState(t, h, id); s != jobPending {
		t.Fatalf("a job waiting for its document should be pending, is %d", s)
	}
	cancel := request(opCancelJob, func(w *ippWriter) { w.add(tagInteger, "job-id", id) }, "")
	if m, _ := readIPP(bufio.NewReader(send(h, "/printers/Laser", cancel, nil).Body), 1<<20); m.code != stOK {
		t.Errorf("cancel: status %#x", m.code)
	}
	if s, _ := jobState(t, h, id); s != jobCanceled {
		t.Errorf("after cancel the job is in state %d", s)
	}
	if m, _ := readIPP(bufio.NewReader(send(h, "/printers/Laser", cancel, nil).Body), 1<<20); m.code != stNotPossible {
		t.Errorf("cancelling twice: status %#x, want not-possible", m.code)
	}
}
