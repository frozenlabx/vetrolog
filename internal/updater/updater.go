package updater

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"vetrolog/internal/version"
)

// UpdateInfo holds details about an available update
type UpdateInfo struct {
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
	ReleaseName    string `json:"releaseName"`
	ReleaseNotes   string `json:"releaseNotes"`
	ReleaseURL     string `json:"releaseUrl"`
	AssetURL       string `json:"assetUrl"`
	AssetName      string `json:"assetName"`
	AssetSize      int64  `json:"assetSize"`
	ChecksumURL    string `json:"checksumUrl,omitempty"`
	PublishedAt    string `json:"publishedAt"`
	HasUpdate      bool   `json:"hasUpdate"`
}

// ProgressEvent is emitted via Wails runtime events during download/extraction
type ProgressEvent struct {
	Percent    int    `json:"percent"`
	Speed      string `json:"speed"`
	Downloaded string `json:"downloaded"`
	Total      string `json:"total"`
	BytesRead  int64  `json:"bytesRead"`
	TotalBytes int64  `json:"totalBytes"`
	Status     string `json:"status"` // "downloading", "extracting", "ready", "error", "cancelled"
	Error      string `json:"error,omitempty"`
}

// GitHubRelease represents GitHub Releases API payload
type GitHubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Body        string        `json:"body"`
	HTMLURL     string        `json:"html_url"`
	PublishedAt string        `json:"published_at"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	Assets      []GitHubAsset `json:"assets"`
}

// GitHubAsset represents a single downloadable artifact on GitHub
type GitHubAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	ContentType        string `json:"content_type"`
}

// releaseRepo is the only repository updates are accepted from.
const releaseRepo = "frozenlabx/vetrolog"

// maxUpdateSize caps a download so a bad response cannot fill the disk.
const maxUpdateSize = 1 << 30

var (
	// releaseTagRe matches the release tags the updater accepts (v1.2.3, v1.2.3-beta.1).
	releaseTagRe = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:-[0-9A-Za-z.]+)?$`)
	// assetNameRe matches a plain release asset file name.
	assetNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	sha256HexRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// Service manages update checks, streaming downloads, extraction, and platform restarts
type Service struct {
	mu            sync.Mutex
	ctx           context.Context
	cancelFunc    context.CancelFunc
	httpClient    *http.Client
	isChecking    bool
	isDownloading bool
	isReady       bool
	lastUpdate    *UpdateInfo
	readyVersion  string
	downloadPath  string
	extractedApp  string

	// Trust anchors. Fixed in production; tests point them at a local server.
	latestReleaseAPI string       // GitHub "latest release" API endpoint
	downloadPrefix   string       // every asset and checksum URL must start with this
	downloadClient   *http.Client // client for asset and checksum downloads
	updatesDir       string       // where downloads are stored; "" = ~/.vetrolog/updates
}

// NewService creates a new updater service
func NewService() *Service {
	return &Service{
		httpClient:       &http.Client{Timeout: 45 * time.Second},
		latestReleaseAPI: "https://api.github.com/repos/" + releaseRepo + "/releases/latest",
		downloadPrefix:   "https://github.com/" + releaseRepo + "/releases/download/",
		downloadClient:   &http.Client{Timeout: 30 * time.Minute},
	}
}

// SetContext sets the Wails runtime context for event emissions
func (s *Service) SetContext(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = ctx
}

// CompareVersions compares two semver strings (e.g. "v1.2.1" vs "v1.2.0").
// Returns 1 if v1 > v2, -1 if v1 < v2, 0 if equal.
func CompareVersions(v1, v2 string) int {
	clean1 := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(v1, "v"), "V"))
	clean2 := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(v2, "v"), "V"))

	parts1 := strings.Split(clean1, ".")
	parts2 := strings.Split(clean2, ".")

	maxLen := len(parts1)
	if len(parts2) > maxLen {
		maxLen = len(parts2)
	}

	for i := 0; i < maxLen; i++ {
		var n1, n2 int
		if i < len(parts1) {
			// strip any pre-release suffixes like -beta
			seg := strings.Split(parts1[i], "-")[0]
			n1, _ = strconv.Atoi(seg)
		}
		if i < len(parts2) {
			seg := strings.Split(parts2[i], "-")[0]
			n2, _ = strconv.Atoi(seg)
		}

		if n1 > n2 {
			return 1
		}
		if n1 < n2 {
			return -1
		}
	}
	return 0
}

// FindBestAsset resolves the most suitable release artifact for current OS & architecture
func FindBestAsset(assets []GitHubAsset, targetOS, targetArch string) *GitHubAsset {
	var candidates []GitHubAsset

	for _, a := range assets {
		name := strings.ToLower(a.Name)
		switch targetOS {
		case "darwin":
			// macOS assets: VetroLog-macOS-Universal.zip or .dmg
			if strings.Contains(name, "macos") || strings.Contains(name, "darwin") {
				candidates = append(candidates, a)
			}
		case "windows":
			// Windows assets: VetroLog-amd64-installer.exe or VetroLog-Windows-x64-Portable.zip
			if strings.Contains(name, "windows") || strings.HasSuffix(name, ".exe") || strings.HasSuffix(name, ".msi") {
				candidates = append(candidates, a)
			}
		case "linux":
			// Linux assets: VetroLog-Linux-amd64.deb or VetroLog-Linux-x64.tar.gz
			if strings.Contains(name, "linux") || strings.HasSuffix(name, ".deb") || strings.HasSuffix(name, ".tar.gz") {
				candidates = append(candidates, a)
			}
		}
	}

	if len(candidates) == 0 {
		return nil
	}

	// Priority heuristics:
	// For macOS: Prefer .zip (contains .app bundle for frictionless in-place restart) over .dmg
	// For Windows: Prefer .exe (installer) over portable .zip
	// For Linux: Prefer .deb over .tar.gz
	for _, c := range candidates {
		name := strings.ToLower(c.Name)
		if targetOS == "darwin" && strings.HasSuffix(name, ".zip") {
			return &c
		}
		if targetOS == "windows" && strings.HasSuffix(name, ".exe") {
			return &c
		}
		if targetOS == "linux" && strings.HasSuffix(name, ".deb") {
			return &c
		}
	}

	// Fallback to first matched candidate
	return &candidates[0]
}

// FormatBytes formats byte count into human-readable representation
func FormatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// FindChecksumAsset searches release assets for a sha256 checksum manifest
func FindChecksumAsset(assets []GitHubAsset) *GitHubAsset {
	for _, a := range assets {
		lower := strings.ToLower(a.Name)
		if lower == "checksums.txt" || lower == "sha256sums" || lower == "sha256sums.txt" {
			return &a
		}
	}
	return nil
}

// FormatSpeed formats bytes/sec transfer speed
func FormatSpeed(bytesPerSec float64) string {
	if bytesPerSec < 1024 {
		return fmt.Sprintf("%.0f B/s", bytesPerSec)
	} else if bytesPerSec < 1024*1024 {
		return fmt.Sprintf("%.1f KB/s", bytesPerSec/1024)
	}
	return fmt.Sprintf("%.1f MB/s", bytesPerSec/(1024*1024))
}

// CheckForUpdate queries GitHub Releases API for newer version
func (s *Service) CheckForUpdate() (*UpdateInfo, error) {
	s.mu.Lock()
	if s.isChecking {
		info := s.lastUpdate
		s.mu.Unlock()
		return info, nil
	}
	s.isChecking = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.isChecking = false
		s.mu.Unlock()
	}()

	req, err := http.NewRequestWithContext(context.Background(), "GET", s.latestReleaseAPI, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create update request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("User-Agent", fmt.Sprintf("VetroLog-Desktop/%s (%s; %s)", version.CurrentVersion, runtime.GOOS, runtime.GOARCH))

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to contact GitHub release server: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned HTTP %d", resp.StatusCode)
	}

	var release GitHubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&release); err != nil {
		return nil, fmt.Errorf("failed to decode release metadata: %w", err)
	}

	hasUpdate := !release.Draft && !release.Prerelease && releaseTagRe.MatchString(release.TagName) &&
		CompareVersions(release.TagName, version.CurrentVersion) > 0

	bestAsset := FindBestAsset(release.Assets, runtime.GOOS, runtime.GOARCH)

	info := &UpdateInfo{
		CurrentVersion: version.CurrentVersion,
		LatestVersion:  release.TagName,
		ReleaseName:    release.Name,
		ReleaseNotes:   release.Body,
		ReleaseURL:     release.HTMLURL,
		PublishedAt:    release.PublishedAt,
		HasUpdate:      hasUpdate,
	}

	if bestAsset != nil {
		info.AssetURL = bestAsset.BrowserDownloadURL
		info.AssetName = bestAsset.Name
		info.AssetSize = bestAsset.Size
	}

	checksumAsset := FindChecksumAsset(release.Assets)
	if checksumAsset != nil {
		info.ChecksumURL = checksumAsset.BrowserDownloadURL
	}

	s.mu.Lock()
	s.lastUpdate = info
	s.mu.Unlock()

	return info, nil
}

// downloadPlan is a release download whose every value came from the backend's
// own update check and passed validation.
type downloadPlan struct {
	version     string
	assetURL    string
	assetName   string
	assetSize   int64
	checksumURL string
}

// validateReleaseURL accepts only <downloadPrefix><tag>/<asset> URLs for the
// given release tag, so a download can only come from this project's releases.
func (s *Service) validateReleaseURL(raw, tag string) (assetName string, err error) {
	rest, ok := strings.CutPrefix(raw, s.downloadPrefix)
	if !ok {
		return "", fmt.Errorf("refusing download from outside %s: %s", s.downloadPrefix, raw)
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] != tag || !assetNameRe.MatchString(parts[1]) {
		return "", fmt.Errorf("refusing unexpected release download URL: %s", raw)
	}
	return parts[1], nil
}

// planDownload validates the last update check's release for download.
func (s *Service) planDownload(info *UpdateInfo) (*downloadPlan, error) {
	if !releaseTagRe.MatchString(info.LatestVersion) {
		return nil, fmt.Errorf("invalid release version %q", info.LatestVersion)
	}
	if info.AssetURL == "" {
		return nil, fmt.Errorf("release %s has no download for this platform", info.LatestVersion)
	}
	name, err := s.validateReleaseURL(info.AssetURL, info.LatestVersion)
	if err != nil {
		return nil, err
	}
	if name != info.AssetName {
		return nil, fmt.Errorf("asset name %q does not match its download URL", info.AssetName)
	}
	// Fail closed: an update that cannot be verified is not installed.
	if info.ChecksumURL == "" {
		return nil, fmt.Errorf("release %s publishes no checksums.txt, so the download cannot be verified; download it manually from %s", info.LatestVersion, info.ReleaseURL)
	}
	if _, err := s.validateReleaseURL(info.ChecksumURL, info.LatestVersion); err != nil {
		return nil, err
	}
	return &downloadPlan{
		version:     info.LatestVersion,
		assetURL:    info.AssetURL,
		assetName:   name,
		assetSize:   info.AssetSize,
		checksumURL: info.ChecksumURL,
	}, nil
}

// StartDownloadUpdate downloads, verifies and unpacks the update found by the
// last CheckForUpdate. assetURL and targetVersion are only cross-checked: the
// download always uses the backend's own release data, never values from the
// UI. Validation errors are returned; download errors are emitted as events.
func (s *Service) StartDownloadUpdate(assetURL, targetVersion string) error {
	s.mu.Lock()
	if s.isDownloading {
		s.mu.Unlock()
		return fmt.Errorf("download already in progress")
	}
	info := s.lastUpdate
	if info == nil || !info.HasUpdate {
		s.mu.Unlock()
		return fmt.Errorf("no update is available: check for updates first")
	}
	if (assetURL != "" && assetURL != info.AssetURL) || (targetVersion != "" && targetVersion != info.LatestVersion) {
		s.mu.Unlock()
		return fmt.Errorf("the requested download does not match the release found by the last update check")
	}
	plan, err := s.planDownload(info)
	if err != nil {
		s.mu.Unlock()
		return err
	}

	// Cancel previous download context if any
	if s.cancelFunc != nil {
		s.cancelFunc()
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancelFunc = cancel
	s.isDownloading = true
	s.isReady = false
	s.readyVersion, s.downloadPath, s.extractedApp = "", "", ""
	wCtx := s.ctx
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			s.isDownloading = false
			s.mu.Unlock()
		}()

		assetPath, appPath, err := s.downloadAndVerify(ctx, plan, func(ev ProgressEvent) { s.emitEvent(wCtx, ev) })
		if err != nil {
			if ctx.Err() != nil {
				s.emitEvent(wCtx, ProgressEvent{Status: "cancelled"})
				return
			}
			s.emitError(wCtx, err.Error())
			return
		}

		s.mu.Lock()
		s.isReady = true
		s.readyVersion = plan.version
		s.downloadPath = assetPath
		s.extractedApp = appPath
		s.mu.Unlock()

		s.emitEvent(wCtx, ProgressEvent{Percent: 100, Status: "ready"})
		if wCtx != nil {
			wailsRuntime.EventsEmit(wCtx, "updater:ready", map[string]interface{}{
				"version":   plan.version,
				"assetPath": assetPath,
				"appPath":   appPath,
				"fileName":  plan.assetName,
			})
		}
	}()

	return nil
}

func (s *Service) updateDirFor(version string) (string, error) {
	base := s.updatesDir
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to resolve user home directory: %w", err)
		}
		base = filepath.Join(home, ".vetrolog", "updates")
	}
	return filepath.Join(base, version), nil
}

// downloadAndVerify fetches the release checksum first, then streams the asset
// to a temporary file while hashing it. The asset is kept only if its SHA-256
// matches the published checksum; on macOS the verified zip is then unpacked.
func (s *Service) downloadAndVerify(ctx context.Context, plan *downloadPlan, progress func(ProgressEvent)) (assetPath, appPath string, err error) {
	updateDir, err := s.updateDirFor(plan.version)
	if err != nil {
		return "", "", err
	}
	// Start clean so nothing from an earlier, unverified attempt can be applied.
	if err := os.RemoveAll(updateDir); err != nil {
		return "", "", fmt.Errorf("failed to clear updates directory: %w", err)
	}
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		return "", "", fmt.Errorf("failed to create updates directory: %w", err)
	}

	expectedHash, err := s.fetchExpectedChecksum(ctx, plan.checksumURL, plan.assetName)
	if err != nil {
		return "", "", fmt.Errorf("cannot verify the update, so it was not downloaded: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", plan.assetURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("failed to create download request: %w", err)
	}
	req.Header.Set("User-Agent", "VetroLog-AutoUpdater/1.0")

	resp, err := s.downloadClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download server returned HTTP %d", resp.StatusCode)
	}

	finalPath := filepath.Join(updateDir, plan.assetName)
	partPath := finalPath + ".part"
	out, err := os.OpenFile(partPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", "", fmt.Errorf("failed to create destination file: %w", err)
	}
	keep := false
	defer func() {
		_ = out.Close()
		if !keep {
			_ = os.Remove(partPath)
		}
	}()

	hasher := sha256.New()
	totalBytes := resp.ContentLength
	if totalBytes <= 0 {
		totalBytes = plan.assetSize
	}
	totalStr := FormatBytes(totalBytes)
	var bytesRead int64
	startTime := time.Now()
	lastEmit := time.Time{}
	body := io.LimitReader(resp.Body, maxUpdateSize+1)

	buf := make([]byte, 32*1024)
	for {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		n, readErr := body.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				return "", "", fmt.Errorf("failed to write download: %w", err)
			}
			hasher.Write(buf[:n])
			bytesRead += int64(n)
			if bytesRead > maxUpdateSize {
				return "", "", fmt.Errorf("download exceeds %s; refusing", FormatBytes(maxUpdateSize))
			}

			now := time.Now()
			if now.Sub(lastEmit) > 100*time.Millisecond || (totalBytes > 0 && bytesRead == totalBytes) {
				var speedStr string
				if elapsed := now.Sub(startTime).Seconds(); elapsed > 0 {
					speedStr = FormatSpeed(float64(bytesRead) / elapsed)
				}
				var percent int
				if totalBytes > 0 {
					percent = int((bytesRead * 100) / totalBytes)
				}
				progress(ProgressEvent{
					Percent:    percent,
					Speed:      speedStr,
					Downloaded: FormatBytes(bytesRead),
					Total:      totalStr,
					BytesRead:  bytesRead,
					TotalBytes: totalBytes,
					Status:     "downloading",
				})
				lastEmit = now
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			return "", "", fmt.Errorf("download interrupted: %w", readErr)
		}
	}
	if err := out.Close(); err != nil {
		return "", "", fmt.Errorf("failed to save download: %w", err)
	}

	computedHash := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(computedHash, expectedHash) {
		return "", "", fmt.Errorf("security verification failed: the download's SHA-256 (%s) does not match the release checksum (%s)", computedHash, expectedHash)
	}
	log.Printf("[VetroLog Updater] Verified SHA-256 for %s: %s", plan.assetName, computedHash)

	if err := os.Rename(partPath, finalPath); err != nil {
		return "", "", fmt.Errorf("failed to save download: %w", err)
	}
	keep = true

	if runtime.GOOS == "darwin" && strings.HasSuffix(strings.ToLower(plan.assetName), ".zip") {
		progress(ProgressEvent{Percent: 100, Status: "extracting", Total: totalStr})
		appDir, err := extractZipApp(finalPath, updateDir)
		if err != nil {
			return "", "", fmt.Errorf("failed to extract macOS app bundle: %w", err)
		}
		appPath = appDir
	}
	return finalPath, appPath, nil
}

// CancelUpdate stops any ongoing download
func (s *Service) CancelUpdate() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancelFunc != nil {
		s.cancelFunc()
		s.cancelFunc = nil
	}
	s.isDownloading = false
	if s.ctx != nil {
		wailsRuntime.EventsEmit(s.ctx, "updater:cancelled", true)
	}
	return nil
}

// ApplyUpdateAndRestart installs the verified download and restarts VetroLog.
// It only applies a download that StartDownloadUpdate completed and verified.
func (s *Service) ApplyUpdateAndRestart(targetVersion string) error {
	s.mu.Lock()
	ready := s.isReady
	readyVersion := s.readyVersion
	extractedApp := s.extractedApp
	downloadPath := s.downloadPath
	s.mu.Unlock()

	if !ready || downloadPath == "" {
		return fmt.Errorf("no verified update is downloaded and ready to apply")
	}
	if targetVersion != "" && targetVersion != readyVersion {
		return fmt.Errorf("the downloaded update is %s, not %s", readyVersion, targetVersion)
	}

	log.Printf("[VetroLog Updater] Applying update for %s (OS: %s)...", readyVersion, runtime.GOOS)

	switch runtime.GOOS {
	case "darwin":
		return s.applyMacOSUpdate(extractedApp, downloadPath)
	case "windows":
		return s.applyWindowsUpdate(downloadPath)
	case "linux":
		return s.applyLinuxUpdate(downloadPath)
	default:
		return fmt.Errorf("automatic upgrade is not supported on OS: %s", runtime.GOOS)
	}
}

// macReplaceScript swaps the app bundle at $1 for the one at $2 after waiting
// $3 seconds for VetroLog to exit, then opens it. The new bundle is copied
// next to the old one first and swapped in with renames, so a failed copy or
// rename leaves (or puts back) the working app instead of deleting it. Paths
// are passed as arguments, never pasted into the script.
const macReplaceScript = `sleep "$3"
cur=$1; new=$2; tmp="$cur.vetrolog-new"; old="$cur.vetrolog-old"
rm -rf "$tmp" "$old"
if ! cp -R "$new" "$tmp"; then rm -rf "$tmp"; open "$cur"; exit 1; fi
if ! mv "$cur" "$old"; then rm -rf "$tmp"; open "$cur"; exit 1; fi
if mv "$tmp" "$cur"; then rm -rf "$old"; else mv "$old" "$cur"; fi
xattr -dr com.apple.quarantine "$cur" 2>/dev/null
open "$cur"
`

// applyMacOSUpdate replaces the current VetroLog.app bundle and launches the new version
func (s *Service) applyMacOSUpdate(newAppPath, zipPath string) error {
	if newAppPath == "" {
		return fmt.Errorf("could not find the extracted VetroLog.app to apply")
	}
	if _, err := os.Stat(filepath.Join(newAppPath, "Contents", "MacOS")); err != nil {
		return fmt.Errorf("the downloaded update does not contain a valid app bundle: %w", err)
	}

	// Detect currently running app bundle
	currentAppPath := ""
	execPath, err := os.Executable()
	if err == nil {
		if idx := strings.Index(execPath, ".app/Contents/MacOS/"); idx != -1 {
			currentAppPath = execPath[:idx+4]
		}
	}

	// Fallback to /Applications/VetroLog.app if running loose in dev mode
	if currentAppPath == "" {
		if _, err := os.Stat("/Applications/VetroLog.app"); err == nil {
			currentAppPath = "/Applications/VetroLog.app"
		}
	}

	if currentAppPath == "" {
		// If running from dev directory, launch the new app bundle directly
		cmd := exec.Command("open", newAppPath)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("failed to open updated app: %w", err)
		}
		go func() {
			time.Sleep(500 * time.Millisecond)
			os.Exit(0)
		}()
		return nil
	}

	cmd := exec.Command("sh", "-c", macReplaceScript, "vetrolog-update", currentAppPath, newAppPath, "1.2")
	detachProcess(cmd)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to initiate macOS app replacement helper: %w", err)
	}

	go func() {
		time.Sleep(300 * time.Millisecond)
		os.Exit(0)
	}()

	return nil
}

// applyWindowsUpdate runs the NSIS installer silently, or shows a portable download.
func (s *Service) applyWindowsUpdate(downloadPath string) error {
	if strings.HasSuffix(strings.ToLower(downloadPath), ".exe") {
		// Start-Process goes through ShellExecute, so the installer can request
		// elevation. The path is read from the environment, not parsed as part
		// of a command line. NSIS installers use /S (case-sensitive) for silent.
		cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"Start-Process -FilePath $env:VETROLOG_INSTALLER -ArgumentList '/S'")
		cmd.Env = append(os.Environ(), "VETROLOG_INSTALLER="+downloadPath)
		detachProcess(cmd)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("failed to launch installer: %w", err)
		}
		go func() {
			time.Sleep(300 * time.Millisecond)
			os.Exit(0)
		}()
		return nil
	}

	// Portable build: show the verified download for the user to unpack.
	if err := exec.Command("explorer.exe", "/select,", downloadPath).Start(); err != nil {
		return fmt.Errorf("please install the downloaded update manually from: %s", downloadPath)
	}
	return nil
}

// applyLinuxUpdate installs the .deb with pkexec and restarts VetroLog.
func (s *Service) applyLinuxUpdate(downloadPath string) error {
	if strings.HasSuffix(strings.ToLower(downloadPath), ".deb") {
		cmd := exec.Command("sh", "-c", `pkexec dpkg -i "$1" && exec /usr/bin/vetrolog`, "vetrolog-update", downloadPath)
		detachProcess(cmd)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("failed to launch deb package installer: %w", err)
		}
		go func() {
			time.Sleep(300 * time.Millisecond)
			os.Exit(0)
		}()
		return nil
	}

	return fmt.Errorf("please install the downloaded update manually from: %s", downloadPath)
}

func (s *Service) emitEvent(ctx context.Context, ev ProgressEvent) {
	if ctx != nil {
		wailsRuntime.EventsEmit(ctx, "updater:progress", ev)
	}
}

func (s *Service) emitError(ctx context.Context, msg string) {
	log.Printf("[VetroLog Updater Error] %s", msg)
	if ctx != nil {
		wailsRuntime.EventsEmit(ctx, "updater:progress", ProgressEvent{
			Status: "error",
			Error:  msg,
		})
	}
}

// extractZipApp extracts a zip archive containing a macOS .app bundle
func extractZipApp(zipPath, targetDir string) (string, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", err
	}
	defer r.Close()

	root, err := filepath.Abs(targetDir)
	if err != nil {
		return "", err
	}

	var appBundlePath string

	for _, f := range r.File {
		destPath := filepath.Join(root, f.Name)
		// Zip slip: every entry must stay inside targetDir.
		if rel, err := filepath.Rel(root, destPath); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("archive entry escapes the update directory: %s", f.Name)
		}
		cleanName := filepath.ToSlash(filepath.Clean(f.Name))

		if strings.HasSuffix(cleanName, ".app") || strings.Contains(cleanName, ".app/") {
			if appBundlePath == "" {
				idx := strings.Index(destPath, ".app")
				if idx != -1 {
					appBundlePath = destPath[:idx+4]
				}
			}
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(destPath, 0755); err != nil {
				return "", err
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
			return "", err
		}

		if f.Mode()&os.ModeSymlink != 0 {
			// App bundles use relative symlinks (e.g. Versions/Current -> A).
			// Allow only relative targets without "..": such links point
			// downward from their own directory, so no chain of them can lead
			// outside the update directory (a textual check could be fooled).
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			target, err := io.ReadAll(io.LimitReader(rc, 4096))
			rc.Close()
			if err != nil {
				return "", err
			}
			if !safeSymlinkTarget(string(target)) {
				return "", fmt.Errorf("archive symlink points outside the update: %s -> %s", f.Name, target)
			}
			if err := os.Symlink(string(target), destPath); err != nil {
				return "", err
			}
			continue
		}

		rc, err := f.Open()
		if err != nil {
			return "", err
		}

		// Ensure executable mode for binary files
		mode := f.Mode().Perm()
		if strings.Contains(destPath, "Contents/MacOS/") {
			mode = 0755
		}

		outFile, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return "", err
		}

		_, err = io.Copy(outFile, rc)
		outFile.Close()
		rc.Close()
		if err != nil {
			return "", err
		}
	}

	if appBundlePath == "" {
		appBundlePath = filepath.Join(root, "VetroLog.app")
	}

	return appBundlePath, nil
}

func safeSymlinkTarget(target string) bool {
	if target == "" || strings.HasPrefix(target, "/") || filepath.IsAbs(target) {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(target), "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// fetchExpectedChecksum downloads the release checksum manifest and returns
// the SHA-256 listed for targetFilename. A missing manifest, a missing entry or
// a malformed hash is an error: the caller must not install unverified files.
func (s *Service) fetchExpectedChecksum(ctx context.Context, checksumURL, targetFilename string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", checksumURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "VetroLog-AutoUpdater/1.0")

	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := s.downloadClient.Do(req.WithContext(tctx))
	if err != nil {
		return "", fmt.Errorf("checksum download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("checksum download returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("checksum download failed: %w", err)
	}

	var found string
	for _, l := range strings.Split(string(body), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		parts := strings.Fields(l)
		if len(parts) < 2 {
			continue
		}
		file := strings.TrimPrefix(parts[1], "*")
		if path.Base(file) != targetFilename {
			continue
		}
		if !sha256HexRe.MatchString(parts[0]) {
			return "", fmt.Errorf("checksum for %s is not a SHA-256 hash", targetFilename)
		}
		if found != "" && !strings.EqualFold(found, parts[0]) {
			return "", fmt.Errorf("checksums.txt lists conflicting hashes for %s", targetFilename)
		}
		found = parts[0]
	}
	if found == "" {
		return "", fmt.Errorf("checksums.txt has no entry for %s", targetFilename)
	}
	return found, nil
}
