package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeConsole struct {
	ts      *httptest.Server
	version string
	status  int
	body    string
	hits    atomic.Int32
	wakes   atomic.Int32
	lastURL atomic.Value
}

const testKey = "test-key-1234567890"

func newFakeConsole(t *testing.T) *fakeConsole {
	f := &fakeConsole{version: "11.1.61", status: 200, body: "{}"}
	f.ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if r.Header.Get("X-API-KEY") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/proxy/network/integration/v1/info":
			_, _ = w.Write([]byte(`{"applicationVersion":"` + f.version + `"}`))
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/proxy/network/v2/api/site/"):
			f.wakes.Add(1)
			f.lastURL.Store(r.URL.Path)
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(f.body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.ts.Close)
	return f
}

func (f *fakeConsole) connect(a *testApp) {
	in := map[string]any{"url": f.ts.URL, "apiKey": testKey}
	out := a.mustDo("PUT", "/api/unifi", in, 409)
	in["fingerprint"] = out["fingerprint"]
	a.mustDo("PUT", "/api/unifi", in, 200)
}

func TestUniFiSaveAsksForUnknownCertificate(t *testing.T) {
	a, f := rolesApp(t), newFakeConsole(t)
	in := map[string]any{"url": f.ts.URL, "site": "", "apiKey": testKey}
	out := a.mustDo("PUT", "/api/unifi", in, 409)
	if out["error"] != "unifi_unknown_cert" || len(out["fingerprint"].(string)) != 64 {
		t.Fatalf("unexpected answer: %v", out)
	}
	if f.hits.Load() != 0 {
		t.Fatal("a request with the key was sent before the certificate was confirmed")
	}
	if _, ok := a.srv.store.UniFi(); ok {
		t.Fatal("saved without confirmation")
	}
	in["fingerprint"] = strings.Repeat("0", 64)
	if out := a.mustDo("PUT", "/api/unifi", in, 409); out["error"] != "unifi_unknown_cert" || f.hits.Load() != 0 {
		t.Fatal("wrong fingerprint accepted")
	}
	in["fingerprint"] = out["fingerprint"]
	if out := a.mustDo("PUT", "/api/unifi", in, 200); out["version"] != "11.1.61" || out["site"] != "default" {
		t.Fatalf("unexpected answer: %v", out)
	}

	get := a.mustDo("GET", "/api/unifi", nil, 200)
	for k, v := range get {
		if s, _ := v.(string); strings.Contains(s, testKey) {
			t.Fatalf("the key is returned in %q", k)
		}
	}

	// Unrelated changes keep the connection, a restart too.
	a.addGroup("Office")
	st, err := openStore(strings.TrimSuffix(a.srv.store.path, "/state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := st.UniFi(); !ok || c.APIKey != testKey {
		t.Fatal("connection lost after another change")
	}
	if fi, _ := os.Stat(a.srv.store.path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode %v", fi.Mode())
	}
}

func TestUniFiSaveRules(t *testing.T) {
	a, f := rolesApp(t), newFakeConsole(t)
	for _, u := range []string{"", "http://192.168.1.1", "https://192.168.1.1/path", "https://user:pw@192.168.1.1", "https://a b", "ftp://x"} {
		if out := a.mustDo("PUT", "/api/unifi", map[string]any{"url": u, "apiKey": testKey}, 400); out["error"] != "invalid_unifi_url" {
			t.Errorf("%q: %v", u, out)
		}
	}
	a.mustDo("PUT", "/api/unifi", map[string]any{"url": f.ts.URL, "site": "../x", "apiKey": testKey}, 400)
	a.mustDo("PUT", "/api/unifi", map[string]any{"url": f.ts.URL}, 400)

	f.connect(a)
	c, _ := a.srv.store.UniFi()
	// An empty key keeps the saved one, but only for the same address.
	a.mustDo("PUT", "/api/unifi", map[string]any{"url": f.ts.URL, "fingerprint": c.CertSHA256}, 200)
	other := newFakeConsole(t)
	a.mustDo("PUT", "/api/unifi", map[string]any{"url": other.ts.URL, "fingerprint": c.CertSHA256}, 400)

	if out := a.mustDo("PUT", "/api/unifi", map[string]any{"url": f.ts.URL, "apiKey": "wrong-key-000", "fingerprint": c.CertSHA256}, 502); out["error"] != "unifi_bad_key" {
		t.Fatalf("wrong key: %v", out)
	}
	f.version = "11.0.9"
	if out := a.mustDo("PUT", "/api/unifi", map[string]any{"url": f.ts.URL, "fingerprint": c.CertSHA256}, 409); out["error"] != "unifi_too_old" {
		t.Fatalf("old version: %v", out)
	}

	a.mustDo("DELETE", "/api/unifi", nil, 200)
	if _, ok := a.srv.store.UniFi(); ok {
		t.Fatal("still configured")
	}

	a.mustDo("POST", "/api/users", map[string]any{"username": "ania", "password": "password-ania-1", "role": "user"}, 201)
	u := a.second()
	u.login("ania", "password-ania-1")
	u.mustDo("GET", "/api/unifi", nil, 403)
	u.mustDo("PUT", "/api/unifi", map[string]any{"url": f.ts.URL, "apiKey": testKey}, 403)
	u.mustDo("DELETE", "/api/unifi", nil, 403)
}

func TestWakeThroughUniFi(t *testing.T) {
	a, f := rolesApp(t), newFakeConsole(t)
	dev := a.mustDo("POST", "/api/devices", map[string]any{
		"name": "pc", "mac": "AA-BB-CC-DD-EE-01", "icmp": false,
		"methods": map[string]bool{"unifi": true},
	}, 201)
	d, _ := a.srv.store.Device(dev["id"].(string))
	wake := func() Result { return wakeUniFi(context.Background(), a.srv.store, mustMAC(t, d.MAC)) }

	if r := wake(); r.OK || r.Err != "UniFi is not set up" {
		t.Fatalf("not configured: %+v", r)
	}
	f.connect(a)

	a.mustDo("POST", "/api/devices/"+d.ID+"/wake", nil, 202)
	waitFor(t, "UniFi request", func() bool { return f.wakes.Load() > 0 })
	if p := f.lastURL.Load(); p != "/proxy/network/v2/api/site/default/wake-on-lan/aa:bb:cc:dd:ee:01" {
		t.Fatalf("path %v", p)
	}
	waitFor(t, "recorded result", func() bool {
		l := a.srv.wakes.State(d.ID).Last
		return len(l) == 1 && l[0].Method == "unifi" && l[0].OK
	})

	f.status, f.body = 400, `{"code":"api.err.WakeOnLanWirelessClient"}`
	if r := wake(); r.OK || r.Err != "UniFi wakes only wired clients" {
		t.Fatalf("wireless: %+v", r)
	}
	f.status, f.body = 302, ""
	if r := wake(); r.OK {
		t.Fatal("redirect treated as success")
	}
	f.ts.Close()
	if r := wake(); r.OK || !strings.Contains(r.Err, "cannot reach") {
		t.Fatalf("console down: %+v", r)
	}
}

func TestDefaultMethodsDoNotUseUniFi(t *testing.T) {
	d, err := deviceInput{Name: "pc", MAC: "aa:bb:cc:dd:ee:01"}.device()
	if err != nil || d.Methods.UniFi {
		t.Fatalf("%v %+v", err, d.Methods)
	}
}

func TestVersionAtLeast(t *testing.T) {
	for v, want := range map[string]bool{"11.1.58": true, "11.1.61": true, "11.2.0": true, "12.0.1": true, "11.1.57": false, "11.0.99": false, "9.5.21": false, "11.1": false, "x": true} {
		if versionAtLeast(v, unifiMinVersion) != want {
			t.Errorf("%s: want %v", v, want)
		}
	}
}

func mustMAC(t *testing.T, s string) net.HardwareAddr {
	t.Helper()
	m, err := net.ParseMAC(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
