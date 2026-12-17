package main

// The local printer: answers a computer's print system the way a driverless
// network printer would, for each printer the print server has.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// remotePrinter is one printer as the print server describes it (/api/status).
type remotePrinter struct {
	Name      string `json:"name"`
	Model     string `json:"model"`
	Available bool   `json:"available"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	Caps      struct {
		Known        bool     `json:"known"`
		Paper        []string `json:"paper"`
		PaperDefault string   `json:"paper_default"`
		Duplex       bool     `json:"duplex"`
		Color        bool     `json:"color"`
	} `json:"caps"`
}

// paper ties the print server's name for a size to the name print dialogs
// use; w and h are hundredths of a millimetre.
type paper struct {
	server, pwg string
	w, h        int
}

var papers = []paper{
	{"A4", "iso_a4_210x297mm", 21000, 29700},
	{"A3", "iso_a3_297x420mm", 29700, 42000},
	{"A5", "iso_a5_148x210mm", 14800, 21000},
	{"A6", "iso_a6_105x148mm", 10500, 14800},
	{"B5", "iso_b5_176x250mm", 17600, 25000},
	{"Letter", "na_letter_8.5x11in", 21590, 27940},
	{"Legal", "na_legal_8.5x14in", 21590, 35560},
	{"Executive", "na_executive_7.25x10.5in", 18415, 26670},
	{"Tabloid", "na_ledger_11x17in", 27940, 43180},
	{"Env10", "na_number-10_4.125x9.5in", 10477, 24130},
	{"EnvDL", "iso_dl_110x220mm", 11000, 22000},
	{"EnvC5", "iso_c5_162x229mm", 16200, 22900},
}

var fallbackPaper = []string{"A4", "A3", "A5", "Letter", "Legal"}

func paperByServer(name string) (paper, bool) {
	for _, p := range papers {
		if p.server == name {
			return p, true
		}
	}
	return paper{}, false
}

// sizes returns the paper a printer offers and which one it starts on.
func (p remotePrinter) sizes() (list []paper, def paper) {
	names := p.Caps.Paper
	if !p.Caps.Known || len(names) == 0 {
		names = fallbackPaper
	}
	for _, n := range names {
		if m, ok := paperByServer(n); ok {
			list = append(list, m)
		}
	}
	if len(list) == 0 {
		list = []paper{papers[0]}
	}
	def = list[0]
	for _, want := range []string{"A4", p.Caps.PaperDefault} { // the printer's own default wins
		for _, m := range list {
			if m.server == want && want != "" {
				def = m
			}
		}
	}
	return list, def
}

func (p remotePrinter) duplex() bool { return p.Caps.Duplex || !p.Caps.Known }

func pretty(name string) string { return strings.ReplaceAll(name, "_", " ") }

// formats are the kinds of document the local printer says it takes, best
// first. PDF goes to the server as it is; page images are wrapped into a PDF.
var formats = func() []string {
	if v := os.Getenv("WEBPRINT_HELPER_FORMATS"); v != "" { // for testing one path
		return strings.Split(v, ",")
	}
	return []string{"application/pdf", "image/pwg-raster", "image/jpeg"}
}()

const (
	maxCopies   = 20
	maxDocument = 400 << 20 // bytes accepted from the print dialog for one job
	margin      = 423       // 4.23 mm in hundredths of a millimetre, a usual laser margin
	rasterDPI   = 300
)

type jobOpts struct {
	copies       int
	sides, media string // media is the server's name; "" = the printer's default
	colour       bool
	orient       int
	pages        string
}

type job struct {
	id            int
	printer       string
	name, user    string
	state         int
	message       string
	created       time.Time
	started, done time.Time
	opts          jobOpts
	file          string
	remote        int // the job's number at the print server, once it has one
	cancel        context.CancelFunc
}

type helper struct {
	mu       sync.Mutex
	cfg      config
	printers []remotePrinter
	offline  string // why the server could not be asked, or ""
	jobs     map[int]*job
	nextID   int
	started  time.Time
	spool    string
	rejected string // a password the server refused; it is not sent again
}

func newHelper(cfg config) (*helper, error) {
	spool, err := os.MkdirTemp("", "webprint-helper-")
	if err != nil {
		return nil, err
	}
	return &helper{cfg: cfg, printers: cfg.Printers, jobs: map[int]*job{}, nextID: 1, started: time.Now(), spool: spool}, nil
}

// refresh asks the print server what printers it has.
func (h *helper) refresh() {
	list, err := fetchPrinters(h.cfg.Server)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		if h.offline == "" {
			log.Printf("print server not reachable: %v", err)
		}
		h.offline = err.Error()
		return
	}
	if h.offline != "" {
		log.Print("print server reachable again")
	}
	h.offline, h.printers = "", list
}

// safeName is what a printer's name may be: letters, digits and a few signs
// that mean nothing to a shell, to PowerShell or in an address.
var safeName = regexp.MustCompile(`^[\p{L}\p{N}._+-]{1,127}$`)

func fetchPrinters(server string) ([]remotePrinter, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(server + "/api/status")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		Printers []remotePrinter `json:"printers"`
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server answered HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil || body.Printers == nil {
		return nil, fmt.Errorf("that address does not answer like a Webprint server")
	}
	// Leave out this helper's own local printers, which the server lists too
	// when it runs on the same computer: a job must not loop back here. And
	// leave out names that are not plain: they go into commands.
	list := body.Printers[:0]
	for _, p := range body.Printers {
		if !strings.HasPrefix(p.Name, "Webprint_") && safeName.MatchString(p.Name) {
			list = append(list, p)
		}
	}
	return list, nil
}

func (h *helper) printer(name string) (remotePrinter, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.printers {
		if p.Name == name || name == "" {
			return p, true
		}
	}
	return remotePrinter{}, false
}

// loopbackHost reports whether a Host header names this computer. A page on
// the web that points a name of its own at 127.0.0.1 fails this.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// serveIPP handles one request from the computer's print system.
func (h *helper) serveIPP(w http.ResponseWriter, r *http.Request) {
	// Only this computer's print system may talk to the helper. A web page in
	// a browser cannot send this content type across sites without asking
	// first, and it is never told yes.
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/ipp" || !loopbackHost(r.Host) || r.Header.Get("Origin") != "" {
		http.Error(w, "not a print request", http.StatusForbidden)
		return
	}
	br := bufio.NewReaderSize(r.Body, 1<<16)
	req, err := readIPP(br, 1<<20)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	answer := func(out *ippWriter) {
		w.Header().Set("Content-Type", "application/ipp")
		w.Write(out.bytes())
	}
	p, ok := h.printer(r.PathValue("name"))
	if !ok {
		answer(newResponse(req, stNotFound, "The print server has no printer with this name."))
		return
	}
	uri := "ipp://" + r.Host + "/printers/" + p.Name

	switch req.code {
	case opGetPrinter:
		out := newResponse(req, stOK, "")
		h.printerAttrs(out, p, uri, req)
		answer(out)

	case opValidateJob:
		if f := req.str("document-format"); f != "" && f != "application/octet-stream" && !contains(formats, f) {
			answer(newResponse(req, stDocFormat, "This printer does not take "+f+"."))
			return
		}
		answer(newResponse(req, stOK, ""))

	case opCreateJob, opPrintJob:
		j := h.newJob(p, req)
		if req.code == opPrintJob {
			if err := h.receive(j, br); err != nil {
				h.finish(j, jobAborted, err.Error())
				answer(newResponse(req, stInternal, err.Error()))
				return
			}
			h.start(j)
		}
		out := newResponse(req, stOK, "")
		h.jobAttrs(out, j, uri)
		answer(out)

	case opSendDocument:
		j := h.findJob(req, r)
		if j == nil {
			answer(newResponse(req, stNotFound, "No such job."))
			return
		}
		h.mu.Lock()
		waiting := j.state == jobPending && j.file == ""
		h.mu.Unlock()
		if !waiting {
			answer(newResponse(req, stNotPossible, "This job already has its document."))
			return
		}
		if err := h.receive(j, br); err != nil {
			h.finish(j, jobAborted, err.Error())
			answer(newResponse(req, stInternal, err.Error()))
			return
		}
		h.start(j)
		out := newResponse(req, stOK, "")
		h.jobAttrs(out, j, uri)
		answer(out)

	case opGetJobAttrs:
		j := h.findJob(req, r)
		if j == nil {
			answer(newResponse(req, stNotFound, "No such job."))
			return
		}
		out := newResponse(req, stOK, "")
		h.jobAttrs(out, j, uri)
		answer(out)

	case opGetJobs:
		finished := req.str("which-jobs") == "completed"
		out := newResponse(req, stOK, "")
		for _, j := range h.listJobs(p.Name) {
			h.mu.Lock()
			over := j.state >= jobCanceled
			h.mu.Unlock()
			if over == finished {
				h.jobAttrs(out, j, uri)
			}
		}
		answer(out)

	case opCancelJob:
		j := h.findJob(req, r)
		if j == nil {
			answer(newResponse(req, stNotFound, "No such job."))
			return
		}
		if !h.cancelJob(j) {
			answer(newResponse(req, stNotPossible, "This job has already gone to the print server. Cancel it in the queue on the print server's page."))
			return
		}
		answer(newResponse(req, stOK, ""))

	case opCancelMyJobs:
		for _, j := range h.listJobs(p.Name) {
			h.cancelJob(j)
		}
		answer(newResponse(req, stOK, ""))

	case opCloseJob, opIdentify:
		answer(newResponse(req, stOK, ""))

	default:
		answer(newResponse(req, stOpUnsupported, "This printer does not do that."))
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// printerAttrs describes the printer: what it is and what it can do.
func (h *helper) printerAttrs(w *ippWriter, p remotePrinter, uri string, req *ippMsg) {
	want, all := map[string]bool{}, true
	for _, n := range req.strs("requested-attributes") {
		want[n] = true
	}
	if len(want) > 0 && !want["all"] && !want["printer-description"] && !want["job-template"] && !want["printer-defaults"] {
		all = false
	}
	add := func(tag byte, name string, vals ...any) {
		if all || want[name] {
			w.add(tag, name, vals...)
		}
	}
	h.mu.Lock()
	active, offline, server, user := 0, h.offline, h.cfg.Server, h.cfg.User
	for _, j := range h.jobs {
		if j.printer == p.Name && j.state < jobCanceled {
			active++
		}
	}
	h.mu.Unlock()
	sizes, def := p.sizes()
	// a stable identity for this printer, in the shape of a UUID
	id := sha256.Sum256([]byte(server + "\x00" + p.Name))
	id[6], id[8] = id[6]&0x0f|0x50, id[8]&0x3f|0x80
	uuid := fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])

	state, message := 3, p.Status // idle
	if active > 0 {
		state = 4
	}
	if p.Detail != "" {
		message = p.Status + ": " + p.Detail
	}
	if offline != "" {
		message = "The print server can't be reached right now."
	}
	info := pretty(p.Name) + " (Webprint)"
	if user != "" {
		info = pretty(p.Name) + " (Webprint, as " + user + ")"
	}

	w.group(tagPrinter)
	add(tagURI, "printer-uri-supported", uri)
	add(tagKeyword, "uri-security-supported", "none")
	add(tagKeyword, "uri-authentication-supported", "none")
	add(tagName, "printer-name", "Webprint_"+p.Name)
	add(tagText, "printer-info", info)
	add(tagText, "printer-location", "")
	add(tagText, "printer-make-and-model", "Webprint "+pretty(p.Name))
	add(tagText, "printer-device-id", "MFG:Webprint;MDL:"+pretty(p.Name)+";CMD:PDF,PWGRaster;")
	add(tagURI, "printer-more-info", server)
	add(tagURI, "printer-uuid", uuid)
	add(tagEnum, "printer-state", state)
	add(tagKeyword, "printer-state-reasons", "none")
	add(tagText, "printer-state-message", message)
	add(tagBoolean, "printer-is-accepting-jobs", true)
	add(tagInteger, "queued-job-count", active)
	add(tagInteger, "printer-up-time", h.uptime(time.Now()))
	add(tagKeyword, "ipp-versions-supported", "1.1", "2.0")
	add(tagKeyword, "ipp-features-supported", "ipp-everywhere")
	add(tagEnum, "operations-supported", opPrintJob, opValidateJob, opCreateJob, opSendDocument, opCancelJob,
		opGetJobAttrs, opGetJobs, opGetPrinter, opCancelMyJobs, opCloseJob, opIdentify)
	add(tagKeyword, "identify-actions-supported", "display")
	add(tagKeyword, "identify-actions-default", "display")
	add(tagCharset, "charset-configured", "utf-8")
	add(tagCharset, "charset-supported", "utf-8")
	add(tagLanguage, "natural-language-configured", "en")
	add(tagLanguage, "generated-natural-language-supported", "en")
	add(tagKeyword, "compression-supported", "none")
	add(tagKeyword, "pdl-override-supported", "attempted")
	add(tagMime, "document-format-default", formats[0])
	add(tagMime, "document-format-supported", append(anys(formats), "application/octet-stream")...)
	add(tagKeyword, "printer-get-attributes-supported", "document-format")
	add(tagBoolean, "multiple-document-jobs-supported", false)
	add(tagInteger, "multiple-operation-time-out", 120)
	add(tagKeyword, "which-jobs-supported", "completed", "not-completed")
	add(tagKeyword, "job-creation-attributes-supported", "copies", "sides", "media", "media-col", "print-color-mode",
		"orientation-requested", "page-ranges", "print-quality")

	add(tagInteger, "copies-default", 1)
	add(tagRange, "copies-supported", ippRange{1, maxCopies})
	add(tagBoolean, "page-ranges-supported", true)
	if p.duplex() {
		add(tagKeyword, "sides-default", "two-sided-long-edge")
		add(tagKeyword, "sides-supported", "one-sided", "two-sided-long-edge", "two-sided-short-edge")
	} else {
		add(tagKeyword, "sides-default", "one-sided")
		add(tagKeyword, "sides-supported", "one-sided")
	}
	add(tagBoolean, "color-supported", p.Caps.Color)
	add(tagKeyword, "print-color-mode-default", "monochrome")
	rasterTypes := []any{"sgray_8"}
	if p.Caps.Color {
		add(tagKeyword, "print-color-mode-supported", "monochrome", "color")
		rasterTypes = append(rasterTypes, "srgb_8")
	} else {
		add(tagKeyword, "print-color-mode-supported", "monochrome")
	}
	add(tagEnum, "orientation-requested-default", 3)
	add(tagEnum, "orientation-requested-supported", 3, 4, 5, 6)
	add(tagEnum, "print-quality-default", 4)
	add(tagEnum, "print-quality-supported", 4)
	add(tagResolution, "printer-resolution-default", ippRes{rasterDPI, rasterDPI})
	add(tagResolution, "printer-resolution-supported", ippRes{rasterDPI, rasterDPI})
	add(tagResolution, "pwg-raster-document-resolution-supported", ippRes{rasterDPI, rasterDPI})
	add(tagKeyword, "pwg-raster-document-type-supported", rasterTypes...)
	add(tagKeyword, "pwg-raster-document-sheet-back", "normal")
	add(tagKeyword, "output-bin-default", "face-down")
	add(tagKeyword, "output-bin-supported", "face-down")

	names, dims, cols := []any{}, []any{}, []any{}
	for _, m := range sizes {
		names = append(names, m.pwg)
		dims = append(dims, sizeCol(m))
		cols = append(cols, mediaCol(m))
	}
	add(tagKeyword, "media-default", def.pwg)
	add(tagKeyword, "media-ready", def.pwg)
	add(tagKeyword, "media-supported", names...)
	add(tagBegCol, "media-size-supported", dims...)
	add(tagBegCol, "media-col-database", cols...)
	add(tagBegCol, "media-col-default", mediaCol(def))
	add(tagBegCol, "media-col-ready", mediaCol(def))
	add(tagKeyword, "media-col-supported", "media-size", "media-top-margin", "media-bottom-margin",
		"media-left-margin", "media-right-margin", "media-source", "media-type")
	for _, side := range []string{"top", "bottom", "left", "right"} {
		add(tagInteger, "media-"+side+"-margin-supported", margin)
	}
	add(tagKeyword, "media-source-supported", "auto")
	add(tagKeyword, "media-type-supported", "stationery")
}

func sizeCol(m paper) ippCol {
	return ippCol{
		{name: "x-dimension", tag: tagInteger, vals: []any{m.w}},
		{name: "y-dimension", tag: tagInteger, vals: []any{m.h}},
	}
}

func mediaCol(m paper) ippCol {
	c := ippCol{{name: "media-size", tag: tagBegCol, vals: []any{sizeCol(m)}}}
	for _, side := range []string{"top", "bottom", "left", "right"} {
		c = append(c, ippAttr{name: "media-" + side + "-margin", tag: tagInteger, vals: []any{margin}})
	}
	return append(c,
		ippAttr{name: "media-source", tag: tagKeyword, vals: []any{"auto"}},
		ippAttr{name: "media-type", tag: tagKeyword, vals: []any{"stationery"}})
}

func (h *helper) uptime(t time.Time) int { return int(t.Sub(h.started)/time.Second) + 1 }

// newJob records a job from a Create-Job or Print-Job request.
func (h *helper) newJob(p remotePrinter, req *ippMsg) *job {
	j := &job{printer: p.Name, name: req.str("job-name"), user: req.str("requesting-user-name"),
		state: jobPending, created: time.Now(), opts: readOpts(p, req)}
	if j.name == "" {
		j.name = req.str("document-name")
	}
	if os.Getenv("WEBPRINT_HELPER_DEBUG") != "" { // what the print dialog asked for, attribute by attribute
		for _, g := range req.groups {
			for _, at := range g.attrs {
				log.Printf("  asked (group %d): %s = %v", g.tag, at.name, at.vals)
			}
		}
		log.Printf("  understood as: %+v", j.opts)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	j.id = h.nextID
	h.nextID++
	h.jobs[j.id] = j
	for id, old := range h.jobs { // forget what finished long ago
		if old.state >= jobCanceled && time.Since(old.done) > time.Hour {
			delete(h.jobs, id)
		}
	}
	return j
}

// readOpts turns what the print dialog chose into the print server's settings.
func readOpts(p remotePrinter, req *ippMsg) jobOpts {
	o := jobOpts{copies: min(max(req.num("copies", 1), 1), maxCopies), sides: req.str("sides"),
		colour: req.str("print-color-mode") == "color" && p.Caps.Color, orient: req.num("orientation-requested", 0)}
	if o.sides == "" || !p.duplex() {
		o.sides = "one-sided"
		if p.duplex() && req.get("sides") == nil {
			o.sides = "two-sided-long-edge" // what the printer says its default is
		}
	}
	sizes, _ := p.sizes()
	pwgName, w, ht := req.str("media"), 0, 0
	if a := req.get("media-col"); a != nil && len(a.vals) > 0 {
		if col, ok := a.vals[0].(ippCol); ok {
			if m := col.member("media-size-name"); m != nil && len(m.vals) > 0 {
				pwgName, _ = m.vals[0].(string)
			}
			if m := col.member("media-size"); m != nil && len(m.vals) > 0 {
				if size, ok := m.vals[0].(ippCol); ok {
					if x, y := size.member("x-dimension"), size.member("y-dimension"); x != nil && y != nil && len(x.vals) > 0 && len(y.vals) > 0 {
						w, _ = x.vals[0].(int)
						ht, _ = y.vals[0].(int)
					}
				}
			}
		}
	}
	for _, m := range sizes {
		if (pwgName != "" && m.pwg == pwgName) || (w > 0 && abs(m.w-w) <= 100 && abs(m.h-ht) <= 100) {
			o.media = m.server
		}
	}
	if a := req.get("page-ranges"); a != nil {
		var parts []string
		for _, v := range a.vals {
			if r, ok := v.(ippRange); ok && r.lo >= 1 && r.hi >= r.lo {
				if r.lo == r.hi {
					parts = append(parts, strconv.Itoa(r.lo))
				} else if r.hi >= 99999 { // "to the end"
					parts = append(parts, fmt.Sprintf("%d-99999", r.lo))
				} else {
					parts = append(parts, fmt.Sprintf("%d-%d", r.lo, r.hi))
				}
			}
		}
		if s := strings.Join(parts, ","); s != "1-99999" {
			o.pages = s
		}
	}
	return o
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// receive stores the document that follows a request's attributes.
func (h *helper) receive(j *job, doc io.Reader) error {
	f, err := os.CreateTemp(h.spool, "job-*")
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(doc, maxDocument+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		os.Remove(f.Name())
		return fmt.Errorf("the document did not arrive whole: %v", err)
	case n == 0:
		os.Remove(f.Name())
		return fmt.Errorf("the print job had no document in it")
	case n > maxDocument:
		os.Remove(f.Name())
		return fmt.Errorf("the document is larger than %d MB", maxDocument>>20)
	}
	h.mu.Lock()
	j.file = f.Name()
	h.mu.Unlock()
	return nil
}

// start sends a received job on its way to the print server.
func (h *helper) start(j *job) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	h.mu.Lock()
	j.state, j.started, j.cancel = jobProcessing, time.Now(), cancel
	h.mu.Unlock()
	go func() {
		defer cancel()
		h.forward(ctx, j)
	}()
}

// finish settles a job. The first ending stands: a cancelled job stays cancelled.
func (h *helper) finish(j *job, state int, message string) {
	h.mu.Lock()
	if j.state >= jobCanceled {
		h.mu.Unlock()
		return
	}
	j.state, j.message, j.done = state, message, time.Now()
	file := j.file
	h.mu.Unlock()
	if file != "" {
		os.Remove(file)
		os.Remove(file + ".pdf")
	}
	switch state {
	case jobCompleted:
		log.Printf("job %d %q on %s: %s", j.id, j.name, j.printer, message)
	case jobAborted:
		log.Printf("job %d %q on %s FAILED: %s", j.id, j.name, j.printer, message)
		notify("Webprint: not printed", fmt.Sprintf("%s: %s", jobTitle(j), message))
	}
}

func jobTitle(j *job) string {
	if j.name != "" {
		return j.name
	}
	return "Print job " + strconv.Itoa(j.id)
}

func (h *helper) cancelJob(j *job) bool {
	h.mu.Lock()
	if j.state >= jobCanceled {
		h.mu.Unlock()
		return false
	}
	cancel := j.cancel
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	h.finish(j, jobCanceled, "Cancelled before it reached the print server.")
	return true
}

// findJob finds the job a request is about: by job-id, or by the number at
// the end of job-uri or of the address the request was sent to.
func (h *helper) findJob(req *ippMsg, r *http.Request) *job {
	id := req.num("job-id", 0)
	if id == 0 {
		for _, s := range []string{req.str("job-uri"), r.URL.Path} {
			if n, err := strconv.Atoi(filepath.Base(s)); err == nil && s != "" {
				id = n
				break
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.jobs[id]
}

func (h *helper) listJobs(printer string) []*job {
	h.mu.Lock()
	defer h.mu.Unlock()
	var list []*job
	for _, j := range h.jobs {
		if j.printer == printer {
			list = append(list, j)
		}
	}
	sort.Slice(list, func(a, b int) bool { return list[a].id < list[b].id })
	return list
}

func (h *helper) jobAttrs(w *ippWriter, j *job, printerURI string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	reason := map[int]string{jobPending: "job-incoming", jobProcessing: "job-printing", jobCanceled: "job-canceled-by-user",
		jobAborted: "aborted-by-system", jobCompleted: "job-completed-successfully"}[j.state]
	w.group(tagJob)
	w.add(tagInteger, "job-id", j.id)
	w.add(tagURI, "job-uri", printerURI+"/"+strconv.Itoa(j.id))
	w.add(tagURI, "job-printer-uri", printerURI)
	w.add(tagEnum, "job-state", j.state)
	w.add(tagKeyword, "job-state-reasons", reason)
	if j.message != "" {
		w.add(tagText, "job-state-message", j.message)
	}
	w.add(tagName, "job-name", jobTitle(j))
	w.add(tagName, "job-originating-user-name", j.user)
	w.add(tagInteger, "time-at-creation", h.uptime(j.created))
	for name, t := range map[string]time.Time{"time-at-processing": j.started, "time-at-completed": j.done} {
		if t.IsZero() {
			w.add(tagNoValue, name, nil)
		} else {
			w.add(tagInteger, name, h.uptime(t))
		}
	}
	w.add(tagInteger, "job-printer-up-time", h.uptime(time.Now()))
}
