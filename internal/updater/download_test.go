package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const testTag = "v9.9.9"

// fakeGitHub serves a "latest release" API response, release assets and a
// checksums.txt over TLS, and records which paths were requested.
type fakeGitHub struct {
	srv      *httptest.Server
	mu       sync.Mutex
	hits     map[string]int
	tag      string
	assets   map[string][]byte // name -> content
	sums     string            // checksums.txt content; "" = not published
	sumsCode int               // HTTP status for checksums.txt (0 = 200)
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// macZip returns a zip holding a minimal VetroLog.app bundle.
func macZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("VetroLog.app/Contents/MacOS/vetrolog")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("#!/bin/sh\necho new\n"))
	_ = zw.Close()
	return buf.Bytes()
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{hits: map[string]int{}, tag: testTag}
	f.assets = map[string][]byte{
		"VetroLog-macOS-Universal.zip": macZip(t),
		"VetroLog-Linux-amd64.deb":     []byte("deb package bytes"),
		"VetroLog-amd64-installer.exe": []byte("MZ installer bytes"),
	}
	var lines []string
	for name, b := range f.assets {
		lines = append(lines, sha(b)+"  "+name)
	}
	f.sums = strings.Join(lines, "\n") + "\n"

	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		f.mu.Unlock()
		dl := "/dl/" + f.tag + "/"
		switch {
		case r.URL.Path == "/api/latest":
			var assets []GitHubAsset
			for name, b := range f.assets {
				assets = append(assets, GitHubAsset{Name: name, Size: int64(len(b)), BrowserDownloadURL: f.srv.URL + dl + name})
			}
			if f.sums != "" {
				assets = append(assets, GitHubAsset{Name: "checksums.txt", BrowserDownloadURL: f.srv.URL + dl + "checksums.txt"})
			}
			_ = json.NewEncoder(w).Encode(GitHubRelease{TagName: f.tag, HTMLURL: f.srv.URL + "/release", Assets: assets})
		case r.URL.Path == dl+"checksums.txt":
			if f.sumsCode != 0 {
				w.WriteHeader(f.sumsCode)
				return
			}
			_, _ = w.Write([]byte(f.sums))
		case strings.HasPrefix(r.URL.Path, dl):
			b, ok := f.assets[strings.TrimPrefix(r.URL.Path, dl)]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) hitCount(suffix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for p, c := range f.hits {
		if strings.HasSuffix(p, suffix) {
			n += c
		}
	}
	return n
}

func (f *fakeGitHub) service(t *testing.T) *Service {
	s := NewService()
	s.httpClient = f.srv.Client()
	s.downloadClient = f.srv.Client()
	s.latestReleaseAPI = f.srv.URL + "/api/latest"
	s.downloadPrefix = f.srv.URL + "/dl/"
	s.updatesDir = t.TempDir()
	return s
}

func waitDownload(t *testing.T, s *Service) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		busy := s.isDownloading
		s.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("download did not finish")
}

func checkedService(t *testing.T, f *fakeGitHub) (*Service, *UpdateInfo) {
	t.Helper()
	s := f.service(t)
	info, err := s.CheckForUpdate()
	if err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if !info.HasUpdate || info.AssetURL == "" {
		t.Fatalf("CheckForUpdate = %+v, want an update with an asset for %s", info, runtime.GOOS)
	}
	return s, info
}

func TestDownloadVerifiesAndBecomesReady(t *testing.T) {
	f := newFakeGitHub(t)
	s, info := checkedService(t, f)

	if err := s.StartDownloadUpdate(info.AssetURL, info.LatestVersion); err != nil {
		t.Fatalf("StartDownloadUpdate: %v", err)
	}
	waitDownload(t, s)

	if !s.isReady || s.readyVersion != testTag {
		t.Fatalf("ready=%v version=%q, want ready %s", s.isReady, s.readyVersion, testTag)
	}
	got, err := os.ReadFile(s.downloadPath)
	if err != nil || !bytes.Equal(got, f.assets[info.AssetName]) {
		t.Fatalf("downloaded file = %v, %q; want the release asset", err, got)
	}
	if _, err := os.Stat(s.downloadPath + ".part"); !os.IsNotExist(err) {
		t.Error("temporary .part file left behind")
	}
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat(filepath.Join(s.extractedApp, "Contents", "MacOS", "vetrolog")); err != nil {
			t.Errorf("app bundle not extracted: %v", err)
		}
	}
	if err := s.ApplyUpdateAndRestart("v0.0.1"); err == nil || !strings.Contains(err.Error(), "not v0.0.1") {
		t.Errorf("ApplyUpdateAndRestart(other version) = %v, want refusal", err)
	}
}

func TestDownloadRefusedWithoutChecksumManifest(t *testing.T) {
	f := newFakeGitHub(t)
	f.sums = ""
	s, info := checkedService(t, f)

	err := s.StartDownloadUpdate(info.AssetURL, info.LatestVersion)
	if err == nil || !strings.Contains(err.Error(), "checksums.txt") {
		t.Fatalf("StartDownloadUpdate = %v, want refusal naming checksums.txt", err)
	}
	if n := f.hitCount(info.AssetName); n != 0 {
		t.Fatalf("asset was requested %d times; nothing should be downloaded", n)
	}
	if err := s.ApplyUpdateAndRestart(""); err == nil {
		t.Fatal("ApplyUpdateAndRestart succeeded with nothing verified")
	}
}

func TestDownloadFailsClosed(t *testing.T) {
	cases := []struct {
		name         string
		setup        func(f *fakeGitHub, asset string)
		wantErr      string
		assetFetched bool
	}{
		{"hash mismatch", func(f *fakeGitHub, asset string) {
			f.assets[asset] = []byte("tampered")
		}, "does not match", true},
		{"no entry for asset", func(f *fakeGitHub, asset string) {
			f.sums = sha([]byte("x")) + "  SomethingElse.zip\n"
		}, "no entry for", false},
		{"malformed hash", func(f *fakeGitHub, asset string) {
			f.sums = "abc123  " + asset + "\n"
		}, "not a SHA-256", false},
		{"conflicting hashes", func(f *fakeGitHub, asset string) {
			f.sums += sha([]byte("other")) + "  " + asset + "\n"
		}, "conflicting", false},
		{"checksum fetch fails", func(f *fakeGitHub, asset string) {
			f.sumsCode = http.StatusNotFound
		}, "HTTP 404", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGitHub(t)
			s, info := checkedService(t, f)
			tc.setup(f, info.AssetName)

			plan, err := s.planDownload(info)
			if err != nil {
				t.Fatalf("planDownload: %v", err)
			}
			assetPath, _, err := s.downloadAndVerify(context.Background(), plan, func(ProgressEvent) {})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("downloadAndVerify = %q, %v; want error containing %q", assetPath, err, tc.wantErr)
			}
			if fetched := f.hitCount(info.AssetName) > 0; fetched != tc.assetFetched {
				t.Errorf("asset fetched = %v, want %v (checksum must be checked first)", fetched, tc.assetFetched)
			}
			dir, _ := s.updateDirFor(testTag)
			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Errorf("update directory not empty after failure: %v", entries)
			}
		})
	}
}

func TestStartDownloadUsesOnlyCheckedRelease(t *testing.T) {
	f := newFakeGitHub(t)
	s := f.service(t)
	if err := s.StartDownloadUpdate(f.srv.URL+"/dl/"+testTag+"/VetroLog-Linux-amd64.deb", testTag); err == nil {
		t.Fatal("download started without an update check")
	}

	s, info := checkedService(t, f)
	for _, tc := range []struct{ url, version string }{
		{"https://evil.example/VetroLog.zip", info.LatestVersion},
		{info.AssetURL, "v99.0.0"},
		{info.AssetURL, "../../../tmp/x"},
	} {
		if err := s.StartDownloadUpdate(tc.url, tc.version); err == nil {
			t.Errorf("StartDownloadUpdate(%q, %q) accepted values that differ from the checked release", tc.url, tc.version)
		}
	}
	if n := f.hitCount(info.AssetName); n != 0 {
		t.Fatalf("asset requested %d times by refused downloads", n)
	}
}

func TestCheckRejectsInvalidTag(t *testing.T) {
	f := newFakeGitHub(t)
	f.tag = "v99.0.0;touch PWNED"
	s := f.service(t)
	info, err := s.CheckForUpdate()
	if err != nil {
		t.Fatal(err)
	}
	if info.HasUpdate {
		t.Fatalf("tag %q offered as an update", f.tag)
	}
}

func TestValidateReleaseURL(t *testing.T) {
	s := NewService()
	base := "https://github.com/frozenlabx/vetrolog/releases/download/"
	ok := base + "v1.7.0/VetroLog-macOS-Universal.zip"
	if name, err := s.validateReleaseURL(ok, "v1.7.0"); err != nil || name != "VetroLog-macOS-Universal.zip" {
		t.Fatalf("validateReleaseURL(%q) = %q, %v", ok, name, err)
	}
	bad := []string{
		"http://github.com/frozenlabx/vetrolog/releases/download/v1.7.0/a.zip",
		"https://github.com/someone/vetrolog/releases/download/v1.7.0/a.zip",
		"https://github.com.evil.example/frozenlabx/vetrolog/releases/download/v1.7.0/a.zip",
		"https://evil.example/" + base + "v1.7.0/a.zip",
		base + "v1.6.0/a.zip", // different tag
		base + "v1.7.0/sub/a.zip",
		base + "v1.7.0/../v1.6.0/a.zip",
		base + "v1.7.0/a.zip?x=1",
		base + "v1.7.0/.hidden",
		base + "v1.7.0/",
	}
	for _, u := range bad {
		if _, err := s.validateReleaseURL(u, "v1.7.0"); err == nil {
			t.Errorf("validateReleaseURL(%q) accepted", u)
		}
	}
}

func writeZip(t *testing.T, entries func(zw *zip.Writer)) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.zip")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries(zw)
	_ = zw.Close()
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func addSymlink(t *testing.T, zw *zip.Writer, name, target string) {
	t.Helper()
	h := &zip.FileHeader{Name: name}
	h.SetMode(os.ModeSymlink | 0o777)
	w, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(target))
}

func TestExtractZipAppRejectsEscapes(t *testing.T) {
	cases := map[string]func(zw *zip.Writer){
		"parent path": func(zw *zip.Writer) {
			w, _ := zw.Create("../evil.txt")
			_, _ = w.Write([]byte("x"))
		},
		"absolute symlink": func(zw *zip.Writer) { addSymlink(t, zw, "VetroLog.app/l", "/etc") },
		"dotdot symlink":   func(zw *zip.Writer) { addSymlink(t, zw, "VetroLog.app/a/b/l", "../x") },
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := extractZipApp(writeZip(t, entries), filepath.Join(dir, "out")); err == nil {
				t.Fatal("extractZipApp accepted an escaping entry")
			}
			if _, err := os.Stat(filepath.Join(dir, "evil.txt")); err == nil {
				t.Fatal("file written outside the target directory")
			}
		})
	}
}

func TestExtractZipAppKeepsBundleSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	zp := writeZip(t, func(zw *zip.Writer) {
		w, _ := zw.Create("VetroLog.app/Contents/Frameworks/F.framework/Versions/A/F")
		_, _ = w.Write([]byte("lib"))
		addSymlink(t, zw, "VetroLog.app/Contents/Frameworks/F.framework/Versions/Current", "A")
	})
	out := t.TempDir()
	app, err := extractZipApp(zp, out)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(out, "VetroLog.app"); app != want {
		t.Errorf("app path = %q, want %q", app, want)
	}
	b, err := os.ReadFile(filepath.Join(app, "Contents/Frameworks/F.framework/Versions/Current/F"))
	if err != nil || string(b) != "lib" {
		t.Fatalf("symlinked framework file = %q, %v", b, err)
	}
}

func TestApplyRequiresVerifiedDownload(t *testing.T) {
	s := NewService()
	if err := s.ApplyUpdateAndRestart(testTag); err == nil {
		t.Fatal("ApplyUpdateAndRestart succeeded without a download")
	}
	// A path set without a completed, verified download must not be applied.
	s.downloadPath = filepath.Join(t.TempDir(), "VetroLog.zip")
	if err := s.ApplyUpdateAndRestart(""); err == nil || !strings.Contains(err.Error(), "verified") {
		t.Fatalf("ApplyUpdateAndRestart = %v, want refusal", err)
	}
}
