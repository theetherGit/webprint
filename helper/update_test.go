package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFetchUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the program")
	}
	asset := assetName(runtime.GOOS, runtime.GOARCH)
	good := "#!/bin/sh\necho webprint-helper v9\n"
	serve, sum := good, fmt.Sprintf("%x", sha256.Sum256([]byte(good)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			fmt.Fprintf(w, "%064d  webprint-helper-other\n%s  %s\n", 0, sum, asset)
		case "/" + asset:
			fmt.Fprint(w, serve)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("WEBPRINT_DOWNLOAD_BASE", server.URL)
	dir := t.TempDir()
	self := filepath.Join(dir, "webprint-helper")
	os.WriteFile(self, []byte("old"), 0o755)
	check := func(what, want string) {
		t.Helper()
		data, _ := os.ReadFile(self)
		left, _ := os.ReadDir(dir)
		if string(data) != want || len(left) != 1 {
			t.Errorf("%s: the program is %q, %d files in its folder", what, data, len(left))
		}
	}

	serve = "#!/bin/sh\necho tampered\n"
	if _, err := fetchUpdate(self); err == nil {
		t.Error("a download that does not match its checksum must be refused")
	}
	check("wrong checksum", "old")

	serve = good
	if v, err := fetchUpdate(self); err != nil || v != "webprint-helper v9" {
		t.Fatalf("update: %q, %v", v, err)
	}
	check("updated", good)
	if st, _ := os.Stat(self); st.Mode().Perm() != 0o755 {
		t.Errorf("the new program has mode %v", st.Mode())
	}
	if v, err := fetchUpdate(self); err != nil || v != "" {
		t.Errorf("already the newest: %q, %v", v, err)
	}
	// nothing is fetched over plain http unless an address was given on purpose
	if _, err := download(server.URL+"/redirect", true, &bytes.Buffer{}, 10); err == nil {
		t.Error("expected an error")
	}
	to := httptest.NewTLSServer(http.RedirectHandler(server.URL+"/checksums.txt", http.StatusFound))
	defer to.Close()
	old := http.DefaultTransport
	http.DefaultTransport = to.Client().Transport
	defer func() { http.DefaultTransport = old }()
	if _, err := download(to.URL, true, &bytes.Buffer{}, 1<<20); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("a redirect to http should be refused: %v", err)
	}
}

// Names from the server go into commands, so only plain ones are used.
func TestPrinterNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"printers":[{"name":"Brother_HL-L2321D"},{"name":"Büro.2"},{"name":"Webprint_X"},{"name":""},
			{"name":"x'; calc; '"},{"name":"a b"},{"name":"$(id)"},{"name":"x’y"},{"name":"a/../b"},{"name":"a\nb"}]}`)
	}))
	defer server.Close()
	list, err := fetchPrinters(server.URL)
	if err != nil || len(list) != 2 || list[0].Name != "Brother_HL-L2321D" || list[1].Name != "Büro.2" {
		t.Errorf("got %+v, %v", list, err)
	}
}

// The helper must not run beside another program that holds 127.0.0.1.
func TestListenNeedsLoopback(t *testing.T) {
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if list, err := listen(other.Addr().(*net.TCPAddr).Port); err == nil {
		for _, l := range list {
			l.Close()
		}
		t.Error("the port is taken on 127.0.0.1, so listen should fail")
	}
}

func TestEmptyGroupsCountAgainstLimit(t *testing.T) {
	data := append([]byte{2, 0, 0, 0x0b, 0, 0, 0, 1}, bytes.Repeat([]byte{tagOperation}, 1<<20)...)
	if _, err := readIPP(bufio.NewReader(bytes.NewReader(append(data, tagEnd))), 1<<20); err == nil {
		t.Error("a request of nothing but group tags should be refused")
	}
}
