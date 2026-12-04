//go:build !windows

package adb

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsValidPackageName(t *testing.T) {
	valid := []string{"com.example.app", "io.flutter.demo_app", "a.b"}
	invalid := []string{"", "app", "com.app; reboot", "com.app$(id)", "com.app`id`", "com.app'", "com.app x", "-com.app", "com..app"}
	for _, p := range valid {
		if !IsValidPackageName(p) {
			t.Errorf("IsValidPackageName(%q) = false, want true", p)
		}
	}
	for _, p := range invalid {
		if IsValidPackageName(p) {
			t.Errorf("IsValidPackageName(%q) = true, want false", p)
		}
	}
}

func TestValidateSandboxPath(t *testing.T) {
	const pkg = "com.example.app"
	valid := []string{
		"databases/app.db",
		"shared_prefs/settings.xml",
		"app_flutter/my db; touch x.db", // odd but harmless once quoted
		"/data/data/com.example.app/databases/app.db",
		"/data/user/0/com.example.app/files/notes.sqlite",
		"/data/user/10/com.example.app/databases/a.db",
	}
	invalid := []string{
		"",
		"../other/x.db",
		"databases/../../../etc/passwd",
		"databases/..",
		"/etc/passwd",
		"/data/data/com.other.app/databases/app.db",
		"/data/data/com.example.app.evil/x.db",
		"/data/data/com.example.app/",
		"/data/data/com.example.app/../com.other/x.db",
		"-n",
		"databases/a\nb.db",
		"databases/a\x00.db",
	}
	for _, p := range valid {
		if err := ValidateSandboxPath(pkg, p); err != nil {
			t.Errorf("ValidateSandboxPath(%q) = %v, want nil", p, err)
		}
	}
	for _, p := range invalid {
		if err := ValidateSandboxPath(pkg, p); err == nil {
			t.Errorf("ValidateSandboxPath(%q) = nil, want error", p)
		}
	}
}

// fakeDevice installs a fake `adb` that behaves like the real one for
// `shell`/`exec-out`: it joins its arguments with spaces and runs the result
// with sh in a "device root" directory. A fake `run-as` drops the package
// name and runs the command inside a separate "sandbox" directory, so a
// command that escapes run-as (e.g. a redirect done by the outer shell) lands
// in the wrong place and is detected.
func fakeDevice(t *testing.T) (c *Client, sandbox, root string) {
	t.Helper()
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	root = filepath.Join(base, "root")
	sandbox = filepath.Join(base, "sandbox")
	for _, d := range []string{bin, root, filepath.Join(sandbox, "databases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	adb := `#!/bin/sh
[ "$1" = "-s" ] && shift 2
shift # shell | exec-out
cd "$FAKE_ROOT" || exit 1
exec sh -c "$*"
`
	runAs := `#!/bin/sh
shift # package name
cd "$FAKE_SANDBOX" || exit 1
exec "$@"
`
	writeExec(t, filepath.Join(bin, "adb"), adb)
	writeExec(t, filepath.Join(bin, "run-as"), runAs)

	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_ROOT", root)
	t.Setenv("FAKE_SANDBOX", sandbox)
	return &Client{adbPath: filepath.Join(bin, "adb")}, sandbox, root
}

func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// hostileNames are valid sandbox paths whose characters would run commands
// if any layer of quoting were missing. Each payload would create PWNED.
var hostileNames = []string{
	"databases/plain.db",
	"databases/with space.db",
	"databases/semi;touch PWNED;.db",
	"databases/sub$(touch PWNED).db",
	"databases/tick`touch PWNED`.db",
	"databases/quote'q;touch PWNED;'.db",
	"databases/amp&&touch PWNED.db",
}

func assertNoPwned(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		_ = filepath.Walk(d, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.Name() == "PWNED" {
				t.Fatalf("injection executed: %s exists", p)
			}
			return nil
		})
	}
}

func TestPushToSandboxQuotesEveryLayer(t *testing.T) {
	c, sandbox, root := fakeDevice(t)
	src := filepath.Join(t.TempDir(), "src.db")
	if err := os.WriteFile(src, []byte("payload\x00\x01binary"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, name := range hostileNames {
		if err := c.PushToSandbox("emulator-5554", "com.example.app", src, name); err != nil {
			t.Fatalf("PushToSandbox(%q): %v", name, err)
		}
		got, err := os.ReadFile(filepath.Join(sandbox, name))
		if err != nil {
			t.Fatalf("PushToSandbox(%q) did not write the file inside the sandbox: %v", name, err)
		}
		if string(got) != "payload\x00\x01binary" {
			t.Fatalf("PushToSandbox(%q) wrote %q", name, got)
		}
	}
	assertNoPwned(t, sandbox, root)
}

func TestExecOutCatQuotesPath(t *testing.T) {
	c, sandbox, root := fakeDevice(t)
	dest := t.TempDir()

	for i, name := range hostileNames {
		want := "content of " + name
		if err := os.WriteFile(filepath.Join(sandbox, name), []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		local := filepath.Join(dest, strings.Repeat("x", i+1)+".db")
		if err := c.ExecOutCat("emulator-5554", "com.example.app", name, local); err != nil {
			t.Fatalf("ExecOutCat(%q): %v", name, err)
		}
		got, _ := os.ReadFile(local)
		if string(got) != want {
			t.Fatalf("ExecOutCat(%q) = %q, want %q", name, got, want)
		}
	}
	assertNoPwned(t, sandbox, root)
}

func TestRunAsAndScriptQuoting(t *testing.T) {
	c, sandbox, root := fakeDevice(t)
	for _, name := range hostileNames {
		if err := os.WriteFile(filepath.Join(sandbox, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sandbox, name+"-wal"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Same shape as the stat check in ensureDatabaseSynced.
		out, err := c.RunAsScript("emulator-5554", "com.example.app", "ls -l "+QuotePosixShell(name)+"* 2>/dev/null")
		if err != nil {
			t.Fatalf("RunAsScript stat for %q: %v", name, err)
		}
		base := filepath.Base(name)
		if !strings.Contains(out, base) || !strings.Contains(out, base+"-wal") {
			t.Fatalf("stat output for %q missing files:\n%s", name, out)
		}

		out, err = c.RunAs("emulator-5554", "com.example.app", "ls", "-la", filepath.Dir(name))
		if err != nil || !strings.Contains(out, base) {
			t.Fatalf("RunAs ls for %q: err=%v out=%s", name, err, out)
		}
	}
	assertNoPwned(t, sandbox, root)
}

func TestClientRejectsBadInputBeforeRunning(t *testing.T) {
	c, sandbox, root := fakeDevice(t)
	src := filepath.Join(t.TempDir(), "src.db")
	_ = os.WriteFile(src, []byte("x"), 0o644)

	if err := c.PushToSandbox("d", "com.app; touch PWNED", src, "databases/a.db"); err == nil {
		t.Error("PushToSandbox accepted an invalid package name")
	}
	if err := c.PushToSandbox("d", "com.example.app", src, "../../PWNED"); err == nil {
		t.Error("PushToSandbox accepted a path outside the sandbox")
	}
	if err := c.ExecOutCat("d", "com.example.app", "/etc/passwd", filepath.Join(t.TempDir(), "x")); err == nil {
		t.Error("ExecOutCat accepted a path outside the sandbox")
	}
	if _, err := c.RunAs("d", "com.app$(touch PWNED)", "id"); err == nil {
		t.Error("RunAs accepted an invalid package name")
	}
	assertNoPwned(t, sandbox, root)
}
