package config

import "testing"

func TestVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		less bool
	}{
		{"1.6.0", "1.6.1", true},
		{"1.10.0", "1.9.9", false},
		{"v2.0.0-beta.1", "1.99.99", false},
		{"1.6.1", "1.6.1", false},
	} {
		a, ok1 := ParseVersion(tc.a)
		b, ok2 := ParseVersion(tc.b)
		if !ok1 || !ok2 || VersionLess(a, b) != tc.less {
			t.Errorf("%s < %s: got %v", tc.a, tc.b, !tc.less)
		}
	}
	for _, bad := range []string{"", "1.6", "1.x.0", "1.6.0.1", "-1.0.0"} {
		if _, ok := ParseVersion(bad); ok {
			t.Errorf("ParseVersion(%q) accepted", bad)
		}
	}
}

func TestLoadDefaultsAndErrors(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://x"}
	c, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || !c.SignupsOpen || c.MigrateDatabaseURL != "postgres://x" || c.RateLimitPerMinute != 120 || c.AuthRateLimit != 30 {
		t.Fatalf("defaults: %+v", c)
	}
	env["SIGNUPS_OPEN"] = "false"
	if c, _ := Load(func(k string) string { return env[k] }); c.SignupsOpen {
		t.Fatal("SIGNUPS_OPEN=false ignored")
	}
	env["MIN_CLIENT_VERSION"] = "latest"
	if _, err := Load(func(k string) string { return env[k] }); err == nil {
		t.Fatal("bad MIN_CLIENT_VERSION accepted")
	}
}

func TestDeviceSignInConfig(t *testing.T) {
	env := map[string]string{"GOOGLE_CLIENT_IDS": "desktop"}
	c, err := Load(func(k string) string { return env[k] })
	if err != nil || c.DeviceSignIn() || len(c.GoogleClientIDs) != 1 {
		t.Fatalf("off by default: %v %v %v", err, c.DeviceSignIn(), c.GoogleClientIDs)
	}
	env["GOOGLE_DEVICE_CLIENT_ID"] = "tv"
	if c, _ := Load(func(k string) string { return env[k] }); c.DeviceSignIn() {
		t.Fatal("on without a secret")
	}
	env["GOOGLE_DEVICE_CLIENT_SECRET"] = "s"
	c, _ = Load(func(k string) string { return env[k] })
	if !c.DeviceSignIn() || len(c.GoogleClientIDs) != 2 || c.GoogleClientIDs[1] != "tv" || c.DevicePollInterval < 5e9 {
		t.Fatalf("on: %+v", c.GoogleClientIDs)
	}
}
