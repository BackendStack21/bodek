package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestVersionRequiresToken(t *testing.T) {
	cases := []struct {
		v    string
		want bool
	}{
		{"v2.0.0", true},
		{"v2.38.6", true},
		{"2.1.0", true},
		{"v3.0.0-rc1", true},
		{"v1.99.9", false},
		{"v0.9.0", false},
		{"", false},
		{"dev", false},
	}
	for _, tc := range cases {
		if got := versionRequiresToken(tc.v); got != tc.want {
			t.Errorf("versionRequiresToken(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
}

func TestWaitSpawnedWithPolicyRequiresToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// When requireToken is true (modern odek >= v2.0), a listener answering 200
	// without our spawned child's stderr token must NEVER pass via grace fallback.
	scan := &tokenScanWriter{w: io.Discard}
	alive := func() bool { return true }
	if err := waitSpawnedWithPolicy(srv.URL, scan, alive, 250*time.Millisecond, true); err == nil {
		t.Fatal("waitSpawnedWithPolicy accepted listener without stderr token when requireToken=true")
	}

	// Once our child emits its stderr token, readiness succeeds immediately.
	_, _ = scan.Write([]byte("WS token: expected-tok\n"))
	if err := waitSpawnedWithPolicy(srv.URL, scan, alive, time.Second, true); err != nil {
		t.Fatalf("waitSpawnedWithPolicy failed even with stderr token: %v", err)
	}
}

func TestProbesDoNotFollowRedirectsAndReject401(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		http.SetCookie(w, &http.Cookie{Name: wsTokenCookie, Value: "stolen-redirect-tok"})
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()

	if _, err := fetchToken(redir.URL); err == nil {
		t.Error("fetchToken followed redirect and returned token")
	}
	if _, err := legacyToken(redir.URL); err == nil {
		t.Error("legacyToken accepted redirect instead of failing")
	}
	if probeReady(redir.URL) {
		t.Error("probeReady accepted 3xx redirect as ready")
	}
	if got := targetHits.Load(); got != 0 {
		t.Errorf("redirect target was hit %d times, want 0", got)
	}

	unauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/models" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer unauth.Close()

	if _, err := legacyToken(unauth.URL); err == nil {
		t.Error("legacyToken accepted 401 Unauthorized as no-auth legacy server")
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/models" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer errSrv.Close()

	if _, err := legacyToken(errSrv.URL); err == nil {
		t.Error("legacyToken accepted 500 Internal Server Error as no-auth legacy server")
	}
}
