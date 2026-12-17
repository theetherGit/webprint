package main

// A minimal IPP client: just enough to ask CUPS for a printer's jobs and how
// each one ended. The command line tools cannot tell a printed job from a
// cancelled one; the job-state attribute can.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"strings"
	"time"
)

const (
	ippOpGetJobs         = 0x000A
	ippOpCupsGetPrinters = 0x4002

	ippTagOperation = 0x01
	ippTagEnd       = 0x03
	ippTagInteger   = 0x21
	ippTagBoolean   = 0x22
	ippTagEnum      = 0x23
	ippTagTextLang  = 0x35
	ippTagNameLang  = 0x36
	ippTagName      = 0x42
	ippTagKeyword   = 0x44
	ippTagURI       = 0x45
	ippTagCharset   = 0x47
	ippTagLanguage  = 0x48

	// job-state values
	jobPending    = 3
	jobHeld       = 4
	jobProcessing = 5
	jobStopped    = 6
	jobCanceled   = 7
	jobAborted    = 8
	jobCompleted  = 9
)

// ippGroup is one attribute group of a response; values are int or string.
type ippGroup struct {
	tag   byte
	attrs map[string][]any
}

func (g ippGroup) str(name string) string {
	if v := g.attrs[name]; len(v) > 0 {
		if s, ok := v[0].(string); ok {
			return s
		}
	}
	return ""
}

func (g ippGroup) num(name string) int {
	if v := g.attrs[name]; len(v) > 0 {
		if n, ok := v[0].(int); ok {
			return n
		}
	}
	return 0
}

func (g ippGroup) strs(name string) []string {
	var out []string
	for _, v := range g.attrs[name] {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// cupsEndpoint says where cupsd listens: CUPS_SERVER if set (a socket path,
// host or host:port), else the usual domain socket, else localhost:631.
func cupsEndpoint() (network, addr string) {
	if s := os.Getenv("CUPS_SERVER"); s != "" {
		if strings.HasPrefix(s, "/") {
			return "unix", s
		}
		if _, _, err := net.SplitHostPort(s); err != nil {
			s = net.JoinHostPort(s, "631")
		}
		return "tcp", s
	}
	for _, sock := range []string{"/run/cups/cups.sock", "/var/run/cups/cups.sock", "/private/var/run/cupsd"} {
		if _, err := os.Stat(sock); err == nil {
			return "unix", sock
		}
	}
	return "tcp", "localhost:631"
}

var ippHTTP = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			network, addr := cupsEndpoint()
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	},
}

func currentUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if name := os.Getenv("USER"); name != "" {
		return name
	}
	return "anonymous"
}

// ippCall sends one IPP request to cupsd and returns the status code and the
// attribute groups of the answer. fill adds the request's own attributes after
// the two every request starts with.
func ippCall(timeout time.Duration, op uint16, fill func(attr func(tag byte, name, value string))) (uint16, []ippGroup, error) {
	var b bytes.Buffer
	b.Write([]byte{2, 0}) // IPP 2.0
	binary.Write(&b, binary.BigEndian, op)
	binary.Write(&b, binary.BigEndian, uint32(1)) // request id
	b.WriteByte(ippTagOperation)
	attr := func(tag byte, name, value string) {
		b.WriteByte(tag)
		binary.Write(&b, binary.BigEndian, uint16(len(name)))
		b.WriteString(name)
		binary.Write(&b, binary.BigEndian, uint16(len(value)))
		b.WriteString(value)
	}
	attr(ippTagCharset, "attributes-charset", "utf-8")
	attr(ippTagLanguage, "attributes-natural-language", "en")
	fill(attr)
	b.WriteByte(ippTagEnd)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/", &b)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/ipp")
	resp, err := ippHTTP.Do(req)
	if err != nil {
		var ue *url.Error // drop the made-up URL from the message
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, nil, fmt.Errorf("CUPS answered HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return 0, nil, err
	}
	return parseIPP(data)
}

// ippProblem turns a failing status code into an error.
func ippProblem(status uint16, groups []ippGroup) error {
	if len(groups) > 0 && groups[0].str("status-message") != "" {
		return errors.New(groups[0].str("status-message"))
	}
	return fmt.Errorf("IPP status 0x%04x", status)
}

// ippGetJobs asks CUPS for a printer's jobs; which is "not-completed" or
// "completed". Each returned group describes one job.
func ippGetJobs(printer, which string, wanted ...string) ([]ippGroup, error) {
	status, groups, err := ippCall(10*time.Second, ippOpGetJobs, func(attr func(tag byte, name, value string)) {
		attr(ippTagURI, "printer-uri", "ipp://localhost/printers/"+url.PathEscape(printer))
		attr(ippTagName, "requesting-user-name", currentUser())
		attr(ippTagKeyword, "which-jobs", which)
		for i, name := range wanted {
			if i == 0 {
				attr(ippTagKeyword, "requested-attributes", name)
			} else {
				attr(ippTagKeyword, "", name) // a further value of the same attribute
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if status >= 0x0400 { // client-error-* or server-error-*
		return nil, ippProblem(status, groups)
	}
	var jobs []ippGroup
	for _, g := range groups {
		if g.tag != ippTagOperation {
			jobs = append(jobs, g)
		}
	}
	return jobs, nil
}

// cupsPing asks cupsd for its printer names: a full question and answer over
// the same socket the print commands use, so success means printing can work.
// It returns how many printers CUPS has.
func cupsPing() (int, error) {
	status, groups, err := ippCall(5*time.Second, ippOpCupsGetPrinters, func(attr func(tag byte, name, value string)) {
		attr(ippTagKeyword, "requested-attributes", "printer-name")
	})
	if err != nil {
		network, addr := cupsEndpoint()
		if network == "tcp" && os.Getenv("CUPS_SERVER") == "" {
			return 0, fmt.Errorf("no CUPS socket found (is /run/cups/cups.sock mounted?) and %s did not answer: %v", addr, err)
		}
		return 0, fmt.Errorf("%s: %v", addr, err)
	}
	const notFound = 0x0406 // how CUPS says "no printers set up": still an answer
	if status >= 0x0400 && status != notFound {
		return 0, ippProblem(status, groups)
	}
	n := 0
	for _, g := range groups {
		if g.tag != ippTagOperation && g.str("printer-name") != "" {
			n++
		}
	}
	return n, nil
}

// parseIPP decodes an IPP response into its attribute groups.
func parseIPP(data []byte) (status uint16, groups []ippGroup, err error) {
	if len(data) < 9 {
		return 0, nil, errors.New("short IPP response")
	}
	status = binary.BigEndian.Uint16(data[2:4])
	pos, last := 8, ""
	take := func() ([]byte, bool) { // a 2-byte length followed by that many bytes
		if pos+2 > len(data) {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(data[pos:]))
		pos += 2
		if pos+n > len(data) {
			return nil, false
		}
		pos += n
		return data[pos-n : pos], true
	}
	for pos < len(data) {
		tag := data[pos]
		pos++
		if tag == ippTagEnd {
			return status, groups, nil
		}
		if tag < 0x10 { // a delimiter: a new attribute group starts
			groups = append(groups, ippGroup{tag: tag, attrs: map[string][]any{}})
			last = ""
			continue
		}
		name, ok1 := take()
		value, ok2 := take()
		if !ok1 || !ok2 || len(groups) == 0 {
			return status, nil, errors.New("malformed IPP response")
		}
		if len(name) > 0 {
			last = string(name)
		}
		var v any
		switch {
		case (tag == ippTagInteger || tag == ippTagEnum) && len(value) == 4:
			v = int(int32(binary.BigEndian.Uint32(value)))
		case tag == ippTagBoolean && len(value) == 1:
			v = int(value[0])
		case (tag == ippTagTextLang || tag == ippTagNameLang) && len(value) >= 4:
			// language length, language, text length, text
			skip := 2 + int(binary.BigEndian.Uint16(value))
			if skip+2 <= len(value) {
				v = string(value[skip+2:])
			}
		case tag >= 0x40: // text, name, keyword, uri, ...
			v = string(value)
		}
		if v != nil && last != "" {
			g := groups[len(groups)-1]
			g.attrs[last] = append(g.attrs[last], v)
		}
	}
	return status, nil, errors.New("IPP response ended early")
}
