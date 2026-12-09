package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"vetrolog/cloud/cloudtest"
	"vetrolog/internal/cloud"
	"vetrolog/internal/core"
)

func cloudHandler(t *testing.T, apiURL string) (http.Handler, *core.Services) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VETROLOG_TELEMETRY", "0")
	t.Setenv("VETROLOG_CLOUD_API_URL", apiURL)
	t.Setenv("VETROLOG_GOOGLE_CLIENT_ID", "web-cid")
	t.Setenv("VETROLOG_GOOGLE_CLIENT_SECRET", "web-secret")
	svcs := core.New("web", 8787)
	t.Cleanup(func() {
		if svcs.Local != nil {
			svcs.Local.Close()
		}
	})
	return newAPIServer(svcs).handler(), svcs
}

func call(t *testing.T, h http.Handler, method, path, body string, out any) int {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
	}
	return w.Code
}

func TestCloudRoutesWhenNotConfigured(t *testing.T) {
	h, _ := cloudHandler(t, "off")
	var st cloud.Status
	if code := call(t, h, "GET", "/api/cloud/status", "", &st); code != 200 || st.Available {
		t.Fatalf("status %d %+v", code, st)
	}
	var e map[string]string
	if code := call(t, h, "POST", "/api/cloud/sign-in", "", &e); code != http.StatusNotFound || e["error"] == "" {
		t.Fatalf("sign-in %d %v", code, e)
	}
}

func TestCloudRoutes(t *testing.T) {
	srv := cloudtest.Start(t)
	h, svcs := cloudHandler(t, srv.URL)

	var begin map[string]string
	if code := call(t, h, "POST", "/api/cloud/sign-in", "", &begin); code != 200 {
		t.Fatalf("sign-in %d %v", code, begin)
	}
	u, _ := url.Parse(begin["url"])
	nonce := u.Query().Get("nonce")
	if nonce == "" {
		t.Fatalf("no nonce in %s", begin["url"])
	}
	// What the Google callback hook does.
	if err := svcs.Cloud.CompleteSignIn(context.Background(), srv.IDToken(t, "dee", nonce), nonce); err != nil {
		t.Fatal(err)
	}
	var st cloud.Status
	if call(t, h, "GET", "/api/cloud/status", "", &st); !st.SignedIn || st.Device.Surface != "vscode" {
		t.Fatalf("status %+v", st)
	}
	var setup map[string]string
	if code := call(t, h, "POST", "/api/cloud/setup", "", &setup); code != 200 || !strings.HasPrefix(setup["recoveryKey"], "VLRK-") {
		t.Fatalf("setup %d %v", code, setup)
	}
	var e map[string]string
	if code := call(t, h, "POST", "/api/cloud/recovery/confirm", `{"key":"VLRK-nope"}`, &e); code != 400 || e["error"] == "" {
		t.Fatalf("bad confirm %d %v", code, e)
	}
	body, _ := json.Marshal(map[string]string{"key": setup["recoveryKey"]})
	if code := call(t, h, "POST", "/api/cloud/recovery/confirm", string(body), nil); code != 200 {
		t.Fatalf("confirm %d", code)
	}
	var devs []cloud.DeviceInfo
	if code := call(t, h, "GET", "/api/cloud/devices", "", &devs); code != 200 || len(devs) != 1 || !devs[0].Current {
		t.Fatalf("devices %d %+v", code, devs)
	}
	if code := call(t, h, "POST", "/api/cloud/sign-out", "", nil); code != 200 {
		t.Fatalf("sign-out %d", code)
	}
	if code := call(t, h, "GET", "/api/cloud/devices", "", &e); code != http.StatusUnauthorized {
		t.Fatalf("devices after sign-out %d", code)
	}
}
