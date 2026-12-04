package adb

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var validPackageNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_]+(\.[a-zA-Z0-9_]+)+$`)

// IsValidPackageName verifies the package name is a valid reverse-DNS Android identifier
func IsValidPackageName(pkg string) bool {
	return validPackageNameRegex.MatchString(pkg)
}

// QuotePosixShell securely escapes arguments for POSIX /bin/sh commands
func QuotePosixShell(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// shellJoin quotes every argument and joins them into one command line.
//
// `adb shell` and `adb exec-out` do NOT pass arguments through individually:
// they join them with spaces and the device's sh parses the result again
// ("We don't escape here, just like ssh(1)" in adb's source). Every argument
// that reaches the device must therefore be quoted for the device shell, or
// spaces and metacharacters in it are re-interpreted there.
func shellJoin(args ...string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = QuotePosixShell(a)
	}
	return strings.Join(quoted, " ")
}

// sandboxAbsPrefix matches the absolute app data directories run-as can access.
var sandboxAbsPrefix = regexp.MustCompile(`^/data/(?:data|user/\d+)/`)

// ValidateSandboxPath checks that a remote path stays inside the app's sandbox.
// Relative paths (e.g. "databases/app.db") resolve against the app's data
// directory under run-as; absolute paths must be under /data/data/<pkg>/ or
// /data/user/<n>/<pkg>/. ".." segments and option-like names are rejected.
func ValidateSandboxPath(packageName, remotePath string) error {
	if remotePath == "" {
		return fmt.Errorf("remote path is empty")
	}
	if strings.ContainsAny(remotePath, "\x00\r\n") {
		return fmt.Errorf("invalid remote path: illegal characters")
	}

	rel := remotePath
	if strings.HasPrefix(remotePath, "/") {
		prefix := sandboxAbsPrefix.FindString(remotePath)
		rest := strings.TrimPrefix(remotePath, prefix)
		if prefix == "" || !strings.HasPrefix(rest, packageName+"/") {
			return fmt.Errorf("remote path must be inside the %s app sandbox: %s", packageName, remotePath)
		}
		rel = strings.TrimPrefix(rest, packageName+"/")
	}

	if rel == "" {
		return fmt.Errorf("remote path does not name a file: %s", remotePath)
	}
	if strings.HasPrefix(rel, "-") {
		// Would be parsed as an option by cat/ls even when quoted.
		return fmt.Errorf("invalid remote path: must not start with '-': %s", remotePath)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return fmt.Errorf("invalid remote path: '..' is not allowed: %s", remotePath)
		}
	}
	return nil
}

func validateTarget(packageName, remotePath string) error {
	if !IsValidPackageName(packageName) {
		return fmt.Errorf("invalid package name format: %q", packageName)
	}
	return ValidateSandboxPath(packageName, remotePath)
}

// Client coordinates low-level ADB command execution.
type Client struct {
	adbPath string
	mu      sync.Mutex
}

var (
	defaultClient *Client
	clientOnce    sync.Once
)

// GetClient returns a singleton ADB client.
func GetClient() *Client {
	clientOnce.Do(func() {
		defaultClient = &Client{
			adbPath: resolveAdbPath(),
		}
	})
	return defaultClient
}

func resolveAdbPath() string {
	// 1. Try PATH
	if p, err := exec.LookPath("adb"); err == nil {
		return p
	}

	// 2. Try ANDROID_HOME / ANDROID_SDK_ROOT
	home := os.Getenv("HOME")
	candidatePaths := []string{
		filepath.Join(home, "Library/Android/sdk/platform-tools/adb"),
		filepath.Join(os.Getenv("ANDROID_HOME"), "platform-tools/adb"),
		filepath.Join(os.Getenv("ANDROID_SDK_ROOT"), "platform-tools/adb"),
		"/opt/homebrew/bin/adb",
		"/usr/local/bin/adb",
	}

	for _, cp := range candidatePaths {
		if cp != "" {
			if _, err := os.Stat(cp); err == nil {
				return cp
			}
		}
	}

	return "adb"
}

// AdbPath returns the resolved adb binary path.
func (c *Client) AdbPath() string {
	return c.adbPath
}

// Run executes an adb command with arguments.
func (c *Client) Run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, c.adbPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("adb command timed out after 8s: %v", args)
		}
		return "", fmt.Errorf("adb error: %v, stderr: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// RunDevice executes an adb command directed to a specific device ID.
func (c *Client) RunDevice(deviceID string, args ...string) (string, error) {
	fullArgs := append([]string{"-s", deviceID}, args...)
	return c.Run(fullArgs...)
}

// RunDeviceShell runs a program on the device with exactly the given argv.
// Each argument is quoted for the device shell, so none is re-interpreted.
func (c *Client) RunDeviceShell(deviceID string, argv ...string) (string, error) {
	return c.RunDevice(deviceID, "shell", shellJoin(argv...))
}

// RunAs runs a program with exactly the given argv inside the debuggable
// application sandbox via run-as.
func (c *Client) RunAs(deviceID, packageName string, argv ...string) (string, error) {
	if !IsValidPackageName(packageName) {
		return "", fmt.Errorf("invalid package name format: %q", packageName)
	}
	return c.RunDeviceShell(deviceID, append([]string{"run-as", packageName}, argv...)...)
}

// RunAsScript runs a shell script inside the application sandbox
// (run-as <pkg> sh -c <script>). The caller must quote any untrusted values
// inside script with QuotePosixShell; the script itself is passed intact.
func (c *Client) RunAsScript(deviceID, packageName, script string) (string, error) {
	return c.RunAs(deviceID, packageName, "sh", "-c", script)
}

// ExecOutCat streams a file directly from the application sandbox onto the local filesystem.
func (c *Client) ExecOutCat(deviceID, packageName, remotePath, localDestPath string) error {
	if err := validateTarget(packageName, remotePath); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Ensure destination directory exists
	if err := os.MkdirAll(filepath.Dir(localDestPath), 0755); err != nil {
		return err
	}

	tmpPath := fmt.Sprintf("%s.downloading.%d", localDestPath, time.Now().UnixNano())
	destFile, err := os.Create(tmpPath)
	if err != nil {
		return err
	}

	cmd := exec.Command(c.adbPath, "-s", deviceID, "exec-out", shellJoin("run-as", packageName, "cat", remotePath))
	cmd.Stdout = destFile
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	_ = destFile.Close()

	if runErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("exec-out failed: %v, stderr: %s", runErr, strings.TrimSpace(stderr.String()))
	}

	return os.Rename(tmpPath, localDestPath)
}

// PushToSandbox writes a local file into the app sandbox safely
func (c *Client) PushToSandbox(deviceID, packageName, localSourcePath, remoteDestPath string) error {
	if err := validateTarget(packageName, remoteDestPath); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	srcFile, err := os.Open(localSourcePath)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	// The path is quoted for the inner `sh -c`, and the whole command line is
	// quoted again for the device shell that adb hands it to. Without the outer
	// layer the device shell (as the `shell` user, outside run-as) performed the
	// `>` redirect itself, so the write failed and metacharacters were live.
	script := "cat > " + QuotePosixShell(remoteDestPath)
	cmd := exec.Command(c.adbPath, "-s", deviceID, "shell", shellJoin("run-as", packageName, "sh", "-c", script))
	cmd.Stdin = srcFile
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed pushing to sandbox: %v, stderr: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// replaceOKMarker is echoed only when every step of ReplaceDatabase succeeded.
// Older adb versions do not propagate the remote exit status, so success is
// confirmed from the output instead.
const replaceOKMarker = "VETROLOG_REPLACE_OK"

// ReplaceDatabase installs tmpPath (already pushed) as the SQLite database at
// dbPath. It first checks the pushed file has the expected size, then removes
// the database's -wal, -shm and -journal files so SQLite cannot replay stale
// state over the new content, and finally renames tmpPath over dbPath (an
// atomic rename within the same directory). Nothing is changed if the size
// check fails.
func (c *Client) ReplaceDatabase(deviceID, packageName, tmpPath, dbPath string, expectedSize int64) error {
	if err := validateTarget(packageName, tmpPath); err != nil {
		return err
	}
	if err := validateTarget(packageName, dbPath); err != nil {
		return err
	}
	q := QuotePosixShell
	script := fmt.Sprintf(
		`[ "$(wc -c < %s)" -eq %d ] && rm -f %s %s %s && mv -f %s %s && echo %s`,
		q(tmpPath), expectedSize,
		q(dbPath+"-wal"), q(dbPath+"-shm"), q(dbPath+"-journal"),
		q(tmpPath), q(dbPath),
		replaceOKMarker,
	)
	out, err := c.RunAsScript(deviceID, packageName, script)
	if err != nil || !strings.Contains(out, replaceOKMarker) {
		return fmt.Errorf("failed to install database on device (size check or rename failed): %v %s", err, strings.TrimSpace(out))
	}
	return nil
}

// RemoveSandboxFile deletes a file in the app sandbox, ignoring "not found".
func (c *Client) RemoveSandboxFile(deviceID, packageName, remotePath string) error {
	if err := validateTarget(packageName, remotePath); err != nil {
		return err
	}
	_, err := c.RunAs(deviceID, packageName, "rm", "-f", remotePath)
	return err
}

// CopyFile helper for caching
func CopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}
