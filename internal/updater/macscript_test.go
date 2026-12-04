//go:build !windows

package updater

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runMacScript runs macReplaceScript with fake open/xattr and returns the
// paths passed to open.
func runMacScript(t *testing.T, cur, newApp string) (opened string, err error) {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "open.log")
	for name, body := range map[string]string{
		"open":  "#!/bin/sh\necho \"$1\" >> \"$OPEN_LOG\"\n",
		"xattr": "#!/bin/sh\nexit 1\n", // like xattr on a bundle without quarantine
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", macReplaceScript, "vetrolog-update", cur, newApp, "0")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "OPEN_LOG="+log)
	runErr := cmd.Run()
	b, _ := os.ReadFile(log)
	return strings.TrimSpace(string(b)), runErr
}

func makeApp(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "Contents", "MacOS", "vetrolog"), []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func appContent(t *testing.T, path string) string {
	b, err := os.ReadFile(filepath.Join(path, "Contents", "MacOS", "vetrolog"))
	if err != nil {
		return "<missing: " + err.Error() + ">"
	}
	return string(b)
}

func TestMacReplaceScriptSwapsBundle(t *testing.T) {
	dir := t.TempDir()
	// Spaces and quotes in paths must not break or inject into the script.
	cur := filepath.Join(dir, `My "Apps"; touch PWNED`, "VetroLog.app")
	newApp := filepath.Join(dir, "updates", "VetroLog.app")
	makeApp(t, cur, "old")
	makeApp(t, newApp, "new")

	opened, err := runMacScript(t, cur, newApp)
	if err != nil {
		t.Fatalf("script failed: %v", err)
	}
	if got := appContent(t, cur); got != "new" {
		t.Fatalf("installed app = %q, want new", got)
	}
	if opened != cur {
		t.Errorf("opened %q, want %q", opened, cur)
	}
	for _, leftover := range []string{cur + ".vetrolog-new", cur + ".vetrolog-old"} {
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Errorf("leftover %s", leftover)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
		t.Fatal("path was executed as shell code")
	}
}

func TestMacReplaceScriptKeepsOldAppOnFailure(t *testing.T) {
	dir := t.TempDir()
	cur := filepath.Join(dir, "VetroLog.app")
	makeApp(t, cur, "old")

	opened, err := runMacScript(t, cur, filepath.Join(dir, "missing", "VetroLog.app"))
	if err == nil {
		t.Fatal("script reported success although the copy failed")
	}
	if got := appContent(t, cur); got != "old" {
		t.Fatalf("installed app = %q after a failed update, want the old app kept", got)
	}
	if opened != cur {
		t.Errorf("old app not reopened: opened %q", opened)
	}
}
