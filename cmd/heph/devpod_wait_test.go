package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/pkg/api"
)

// TestDevPodWaitCLIProcess runs the production entry point with the fixture's TLS root.
func TestDevPodWaitCLIProcess(t *testing.T) {
	cert := os.Getenv("HEPH_TEST_DEVPOD_WAIT_CERT")
	if cert == "" {
		return
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(cert)) {
		t.Fatal("invalid devpod fixture certificate")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	http.DefaultTransport = transport
	args := slices.Index(os.Args, "--")
	if args < 0 {
		t.Fatal("missing devpod fixture command")
	}
	os.Args = append([]string{"heph"}, os.Args[args+1:]...)
	main()
	os.Exit(0)
}

// heph devpod wait prints the latest state at a local timeout with exit 124, and a --uid pins
// the instance across the wait and its continuation. The request lists are exact, so a timed
// out wait cannot sneak in a write on the way out.
func TestDevPodWaitCLI(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := t.TempDir()
	wait := []string{"--json", "devpod", "wait", "studio"}
	const get25 = "GET /api/v1/devpods/studio/wait?timeout_seconds=25"
	const get1 = "GET /api/v1/devpods/studio/wait?timeout_seconds=1"

	for _, tc := range []struct {
		name, status, diagnostic string
		code                     int
		args, requests           []string
		conflict                 bool
	}{
		{name: "succeeded", status: "Running", args: wait, requests: []string{get25}},
		{name: "timeout", status: "Pending", diagnostic: "timed out", code: 124,
			args: append(slices.Clone(wait), "--wait-timeout=200ms"), requests: []string{get1}},
		// The timeout snapshot carries the uid, so the caller can keep waiting on the same
		// instance instead of creating a new DevPod.
		{name: "timeout-with-uid", status: "Pending", diagnostic: "timed out", code: 124,
			args:     append(slices.Clone(wait), "--uid=deployment", "--wait-timeout=200ms"),
			requests: []string{get1 + "&uid=deployment"}},
		{name: "conflict", status: "Running", diagnostic: "DevPod instance changed", code: 1, conflict: true,
			args: append(slices.Clone(wait), "--uid=other"), requests: []string{get25 + "&uid=other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan string, len(tc.requests)+1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request := r.Method + " " + r.URL.RequestURI()
				if r.URL.Path != "/api/v1/devpods/studio/wait" {
					http.NotFound(w, r)
					return
				}
				select {
				case requests <- request:
				default:
					t.Error("unexpected extra request", request)
					http.Error(w, "too many requests", http.StatusBadRequest)
					return
				}
				if r.Header.Get("Authorization") != "Bearer wait-fixture" {
					t.Error("missing fixture authorization")
				}
				if tc.conflict {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":{"code":"CONFLICT","message":"DevPod instance changed"}}`))
					return
				}
				fmt.Fprintf(w, `{"name":"studio","uid":"deployment","status":%q,"ports":[],"created_at":"2026-12-03T00:00:00Z","last_active_at":"2026-12-03T00:00:00Z","started_at":"2026-12-03T00:00:00Z","idle_timeout_minutes":30,"max_runtime_minutes":0}`, tc.status)
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			args := append([]string{"-test.run=^TestDevPodWaitCLIProcess$", "--", "--server", server.URL}, tc.args...)
			cmd := exec.CommandContext(ctx, executable, args...)
			cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config, "HEPH_TOKEN=wait-fixture", "HEPH_GIT_TOKEN=", "HEPH_TEST_DEVPOD_WAIT_CERT="+string(cert))
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			wantCode := 0
			if tc.diagnostic != "" {
				wantCode = 1
			}
			if tc.code != 0 {
				wantCode = tc.code
			}
			exitCode := 0
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatal(err)
				}
				exitCode = exitErr.ExitCode()
			}
			if exitCode != wantCode || !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Fatalf("exit = %d, want %d, stdout = %q, stderr = %q", exitCode, wantCode, &stdout, &stderr)
			}
			// A refused wait short-circuits before any observation is printed.
			if !tc.conflict {
				var result api.DevPodInfo
				if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
					t.Fatalf("stdout must contain one JSON result: %v: %q", err, &stdout)
				}
				if result.Name != "studio" || result.Status != tc.status {
					t.Errorf("devpod = %q (%s), want studio (%s)", result.Name, result.Status, tc.status)
				}
			}
			var got []string
			for len(requests) > 0 {
				got = append(got, <-requests)
			}
			if !slices.Equal(got, tc.requests) {
				t.Errorf("requests = %v, want %v", got, tc.requests)
			}
		})
	}
}
