package main

// Replacing this program with the newest release, and deleting it.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const maxProgram = 200 << 20 // bytes; far more than a release file has

// releaseBase is where release files are, with the same environment variables
// as the installers: WEBPRINT_DOWNLOAD_BASE, WEBPRINT_REPO, WEBPRINT_VERSION.
func releaseBase() (base string, httpsOnly bool) {
	if base := os.Getenv("WEBPRINT_DOWNLOAD_BASE"); base != "" {
		return strings.TrimRight(base, "/"), false
	}
	repo := "theetherGit/webprint"
	if r := os.Getenv("WEBPRINT_REPO"); r != "" {
		repo = r
	}
	if v := os.Getenv("WEBPRINT_VERSION"); v != "" && v != "latest" {
		return "https://github.com/" + repo + "/releases/download/" + v, true
	}
	return "https://github.com/" + repo + "/releases/latest/download", true
}

// assetName is what scripts/build-helper.sh calls this system's build.
func assetName(goos, goarch string) string {
	switch goos {
	case "darwin":
		return "webprint-helper-macos-" + goarch
	case "windows":
		return "webprint-helper-windows-amd64.exe" // ARM Windows runs it too
	}
	return "webprint-helper-" + goos + "-" + goarch
}

// checksumFor finds a file's SHA-256 in a checksum list, or returns "".
func checksumFor(list, asset string) string {
	for _, line := range strings.Split(list, "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == asset {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

// program is the path of this program's own file.
func program() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(self)
}

// download copies what is at an address to w and returns its SHA-256.
func download(address string, httpsOnly bool, w io.Writer, limit int64) (string, error) {
	client := &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if httpsOnly && r.URL.Scheme != "https" {
			return errors.New("sent on to an address that is not https")
		}
		return nil
	}}
	resp, err := client.Get(address)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered HTTP %d", address, resp.StatusCode)
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, sum), io.LimitReader(resp.Body, limit+1))
	if err == nil && n > limit {
		err = errors.New("the file is larger than expected")
	}
	return hex.EncodeToString(sum.Sum(nil)), err
}

func fileSum(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return ""
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// fetchUpdate replaces the program at self with the newest release, once the
// download matches the release's checksum and runs here. It returns the new
// version, or "" if self is that release already.
func fetchUpdate(self string) (string, error) {
	base, httpsOnly := releaseBase()
	asset := assetName(runtime.GOOS, runtime.GOARCH)
	var list strings.Builder
	if _, err := download(base+"/checksums.txt", httpsOnly, &list, 1<<20); err != nil {
		return "", err
	}
	want := checksumFor(list.String(), asset)
	if want == "" {
		return "", errors.New("the release has no build for this computer (" + asset + ")")
	}
	if fileSum(self) == want {
		return "", nil
	}

	// next to where it goes, so that putting it in place is a single rename
	tmp, err := os.CreateTemp(filepath.Dir(self), ".webprint-helper-*"+filepath.Ext(asset))
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	got, err := download(base+"/"+asset, httpsOnly, tmp, maxProgram)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if got != want {
		return "", errors.New("the download does not match its checksum")
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return "", err
	}
	fresh, err := command(30*time.Second, tmp.Name(), "version")
	if err != nil {
		return "", fmt.Errorf("the new program does not run on this computer: %v", err)
	}
	return fresh, replaceProgram(tmp.Name(), self)
}

func update() int {
	self, err := program()
	if err != nil {
		fmt.Println("Could not tell where this program is:", err)
		return 1
	}
	fmt.Println("Looking for a newer release ...")
	fresh, err := fetchUpdate(self)
	if err != nil {
		fmt.Println("Not updated:", err)
		return 1
	}
	if fresh == "" {
		fmt.Println("This is already the newest release (" + version + ").")
		return 0
	}
	fmt.Println("Updated", self, "to", fresh+".")

	cfg, err := loadConfig()
	if err != nil || cfg.Server == "" {
		return 0 // not set up, so nothing is running
	}
	if answers, _ := helperInfo(cfg.Port); !answers {
		fmt.Println("The helper is not running. Start it with: webprint-helper restart")
		return 0
	}
	next := exec.Command(self, "restart") // the new program starts the new helper
	next.Stdout, next.Stderr = os.Stdout, os.Stderr
	if next.Run() != nil {
		return 1
	}
	return 0
}
