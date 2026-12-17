package main

// Passing a job on: the document a print dialog sent goes to the print
// server's /print, the same way the web page sends one.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// sniff says what kind of document a file is, from its first bytes.
func sniff(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 1024)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	switch {
	case bytes.Contains(head, []byte("%PDF-")):
		return "pdf"
	case bytes.HasPrefix(head, []byte(rasterSync)):
		return "raster"
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return "jpg"
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n")):
		return "png"
	}
	return ""
}

// fileName makes a job's title into a file name the server will accept.
func fileName(title, ext string) string {
	title = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return ' '
		}
		return r
	}, title)
	title = strings.Join(strings.Fields(title), " ")
	for _, known := range []string{".pdf", ".jpg", ".jpeg", ".png"} { // no "report.pdf.pdf"
		if len(title) > len(known) && strings.EqualFold(title[len(title)-len(known):], known) {
			title = title[:len(title)-len(known)]
		}
	}
	if r := []rune(title); len(r) > 120 {
		title = string(r[:120])
	}
	if strings.Trim(title, ". ") == "" {
		title = "Document"
	}
	return title + "." + ext
}

func (h *helper) forward(ctx context.Context, j *job) {
	h.mu.Lock()
	cfg, file, opts, rejected := h.cfg, j.file, j.opts, h.rejected
	h.mu.Unlock()
	// setup may have saved a new password since this helper started
	if fresh, err := loadConfig(); err == nil && fresh.Server == cfg.Server && fresh.Password != "" {
		cfg.Password = fresh.Password
	}
	if cfg.Password == rejected {
		h.finish(j, jobAborted, "The print server refused the saved password. Run \"webprint-helper setup\" to enter the current one.")
		return
	}

	kind := sniff(file)
	switch kind {
	case "raster":
		in, err := os.Open(file)
		if err == nil {
			var out *os.File
			if out, err = os.Create(file + ".pdf"); err == nil {
				_, err = rasterToPDF(in, out)
				if cerr := out.Close(); err == nil {
					err = cerr
				}
			}
			in.Close()
		}
		if err != nil {
			h.finish(j, jobAborted, err.Error())
			return
		}
		file, kind = file+".pdf", "pdf"
	case "":
		h.finish(j, jobAborted, "The print dialog sent a kind of document this helper does not pass on (it takes PDF, page images, JPEG and PNG).")
		return
	}

	var status int
	var body map[string]any
	var err error
	for attempt, wait := 0, []time.Duration{3 * time.Second, 10 * time.Second}; ; attempt++ {
		status, body, err = upload(ctx, cfg, j.printer, opts, file, fileName(jobTitle(j), kind))
		// Try again only if the server was never reached, so nothing prints twice.
		var op *net.OpError
		if err == nil || attempt >= len(wait) || !errors.As(err, &op) || op.Op != "dial" {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait[attempt]):
		}
	}
	text := func(key string) string { s, _ := body[key].(string); return s }
	if status == http.StatusAccepted { // the server is still working on it: ask until it is done
		status, body, err = waitForJob(ctx, cfg.Server, text("job"))
	}
	switch {
	case ctx.Err() == context.Canceled:
		h.finish(j, jobCanceled, "Cancelled.")
	case err != nil:
		h.finish(j, jobAborted, "The print server can't be reached: "+plain(err))
	case status == http.StatusOK:
		msg := "Sent to the print server"
		if n, ok := body["job_id"].(float64); ok && n > 0 {
			h.mu.Lock()
			j.remote = int(n)
			h.mu.Unlock()
			msg += " as job " + strconv.Itoa(int(n))
		}
		if n, ok := body["sheets"].(float64); ok && n > 0 {
			if int(n) == 1 {
				msg += ", 1 sheet"
			} else {
				msg += fmt.Sprintf(", %d sheets", int(n))
			}
		}
		if w := text("warning"); w != "" {
			msg += ". " + w
		}
		h.finish(j, jobCompleted, msg)
	case status == http.StatusUnauthorized:
		h.mu.Lock()
		h.rejected = cfg.Password
		h.mu.Unlock()
		h.finish(j, jobAborted, "The print server refused the saved password. Run \"webprint-helper setup\" to enter the current one.")
	default:
		reason := text("error")
		if reason == "" {
			reason = "the print server answered HTTP " + strconv.Itoa(status)
		}
		h.finish(j, jobAborted, reason)
	}
}

// plain shortens a network error to its cause.
func plain(err error) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "it took too long"
	}
	return err.Error()
}

// upload posts one document with its settings and returns the server's answer.
func upload(ctx context.Context, cfg config, printer string, o jobOpts, path, name string) (int, map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	onOff := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	fields := [][2]string{ // the password goes first: the server stops reading early if it is wrong
		{"password", cfg.Password}, {"printer", printer}, {"copies", strconv.Itoa(o.copies)},
		{"duplex", onOff(o.sides != "one-sided")}, {"flip", "long"}, {"color", onOff(o.colour)},
	}
	if o.sides == "two-sided-short-edge" {
		fields[4][1] = "short"
	}
	switch o.orient {
	case 3, 6:
		fields = append(fields, [2]string{"orientation", "3"})
	case 4, 5:
		fields = append(fields, [2]string{"orientation", "4"})
	}
	if o.media != "" {
		fields = append(fields, [2]string{"change_paper", "on"}, [2]string{"media", o.media})
	}
	if o.pages != "" {
		fields = append(fields, [2]string{"page_mode", "custom"}, [2]string{"pages", o.pages})
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		var err error
		for _, kv := range fields {
			if err == nil {
				err = mw.WriteField(kv[0], kv[1])
			}
		}
		if err == nil {
			var part io.Writer
			if part, err = mw.CreateFormFile("file", name); err == nil {
				_, err = io.Copy(part, f)
			}
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Server+"/print", pr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return do(req)
}

var httpClient = &http.Client{} // no overall timeout: uploads are bounded by each job's own deadline

func do(req *http.Request) (int, map[string]any, error) {
	req.Header.Set("User-Agent", "webprint-helper")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var body map[string]any
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	if body == nil {
		body = map[string]any{}
	}
	return resp.StatusCode, body, nil
}

// waitForJob follows a job the server said it was still working on.
func waitForJob(ctx context.Context, server, id string) (int, map[string]any, error) {
	for {
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/api/job/"+id, nil)
		if err != nil {
			return 0, nil, err
		}
		status, body, err := do(req)
		if err != nil {
			return 0, nil, err
		}
		if status != http.StatusOK {
			return status, body, nil
		}
		switch body["state"] {
		case "done":
			return http.StatusOK, body, nil
		case "failed":
			return http.StatusBadRequest, body, nil
		}
	}
}
