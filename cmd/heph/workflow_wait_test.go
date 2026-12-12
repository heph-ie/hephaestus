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
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/pkg/api"
)

// TestWorkflowWaitCLIProcess runs the production entry point with the fixture's TLS root.
func TestWorkflowWaitCLIProcess(t *testing.T) {
	cert := os.Getenv("HEPH_TEST_WORKFLOW_WAIT_CERT")
	if cert == "" {
		return
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(cert)) {
		t.Fatal("invalid workflow fixture certificate")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	http.DefaultTransport = transport
	args := slices.Index(os.Args, "--")
	if args < 0 {
		t.Fatal("missing workflow fixture command")
	}
	os.Args = append([]string{"heph"}, os.Args[args+1:]...)
	main()
	os.Exit(0)
}

func TestWorkflowWaitCLI(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := t.TempDir()
	manifest := filepath.Join(config, "workflow.yaml")
	if err := os.WriteFile(manifest, []byte("kind: Workflow\n"), 0600); err != nil {
		t.Fatal(err)
	}
	submit := []string{"submit", "--manifest", manifest}
	submitWait := append(slices.Clone(submit), "--wait")
	wait := []string{"wait", "pipe"}
	const post = "POST /api/v1/workflows"
	const get = "GET /api/v1/workflows/pipe/wait?timeout_seconds=25"
	get1 := "GET /api/v1/workflows/pipe/wait?timeout_seconds=1"

	for _, tc := range []struct {
		name, status, diagnostic string
		code                     int
		args, requests           []string
		interrupt, blockWait     bool
		submitDelay              time.Duration
	}{
		{name: "succeeded", status: "Succeeded", args: wait, requests: []string{get, get}},
		{name: "failed", status: "Failed", diagnostic: "Failed", args: wait, requests: []string{get, get}},
		{name: "error", status: "Error", diagnostic: "Error", args: wait, requests: []string{get, get}},
		// The wait pins the submitted run: the first window already carries the uid the
		// submission returned.
		{name: "submit-wait", status: "Succeeded", args: submitWait, requests: []string{post, get + "&uid=u1", get + "&uid=u1"}},
		{name: "submit-async", status: "Running", args: submit, requests: []string{post}},
		// A --uid names the run in every window, so a continued wait cannot follow a rebuild.
		{name: "uid", status: "Succeeded", args: append(slices.Clone(wait), "--uid=u1"),
			requests: []string{get + "&uid=u1", get + "&uid=u1"}},
		// A local timeout prints the latest state, exits 124, and stops before another
		// window: the deadline is checked between windows, so the first window is the
		// smallest the server accepts.
		{name: "timeout", diagnostic: "timed out", code: 124, status: "Running", args: append(slices.Clone(submitWait), "--wait-timeout=200ms"), requests: []string{post, get1 + "&uid=u1"}},
		{name: "interrupt", diagnostic: "waiting for workflow", args: wait, requests: []string{get}, blockWait: true, interrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.interrupt && runtime.GOOS == "windows" {
				t.Skip("os.Process.Signal does not deliver os.Interrupt on Windows")
			}
			requests := make(chan string, len(tc.requests)+1)
			waiting := make(chan struct{}, 1)
			canceled := make(chan struct{}, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request := r.Method + " " + r.URL.RequestURI()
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
				status := "Running"
				switch {
				case request == post:
					time.Sleep(tc.submitDelay)
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"name":"pipe","uid":"u1","status":"Running","created_at":"2026-12-03T00:00:00Z","nodes":[]}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workflows/pipe/wait":
					select {
					case waiting <- struct{}{}:
					default:
						status = tc.status
					}
					if tc.blockWait {
						<-r.Context().Done()
						select {
						case canceled <- struct{}{}:
						default:
						}
						return
					}
				default:
					http.NotFound(w, r)
					return
				}
				fmt.Fprintf(w, `{"name":"pipe","status":%q,"created_at":"2026-12-03T00:00:00Z","nodes":[]}`, status)
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			args := append([]string{"-test.run=^TestWorkflowWaitCLIProcess$", "--", "--server", server.URL, "--json", "workflow"}, tc.args...)
			cmd := exec.CommandContext(ctx, executable, args...)
			cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config, "HEPH_TOKEN=wait-fixture", "HEPH_GIT_TOKEN=", "HEPH_TEST_WORKFLOW_WAIT_CERT="+string(cert))
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if tc.interrupt {
				select {
				case <-waiting:
					if err := cmd.Process.Signal(os.Interrupt); err != nil {
						t.Error(err)
					}
				case <-ctx.Done():
					t.Error("CLI did not start waiting")
				}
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
			if tc.blockWait {
				select {
				case <-canceled:
				case <-ctx.Done():
					t.Error("CLI did not cancel the wait request")
				}
				if stdout.Len() != 0 {
					t.Errorf("interrupted wait wrote stdout: %q", &stdout)
				}
			} else {
				var result api.WorkflowInfo
				if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
					t.Fatalf("stdout must contain one JSON result: %v: %q", err, &stdout)
				}
				if result.Name != "pipe" || result.Status != tc.status {
					t.Errorf("workflow = %q (%s), want pipe (%s)", result.Name, result.Status, tc.status)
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
