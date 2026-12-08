package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/fakeingest"
	"github.com/neo-tax/harness-plugins/internal/queue"
	"github.com/neo-tax/harness-plugins/internal/telemetry"
)

type fixture struct {
	t    *testing.T
	fake *fakeingest.Server
	srv  *httptest.Server
	dir  string
	now  time.Time
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, dir: t.TempDir(), now: time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)}
	f.fake = fakeingest.New(fakeingest.Options{Now: func() time.Time { return f.now }})
	f.srv = httptest.NewServer(f.fake)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) enroll() {
	f.t.Helper()
	if err := enroll.Login(context.Background(), enroll.Options{
		DataDir: f.dir, Server: f.srv.URL, Token: "et", Email: "e@example.com", Harness: "claude-code", AgentVersion: "test",
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) headers() (map[string]string, error) {
	return telemetry.Headers(context.Background(), telemetry.Options{DataDir: f.dir, Now: func() time.Time { return f.now }})
}

func (f *fixture) fault(mode string) {
	f.t.Helper()
	resp, err := http.Post(f.srv.URL+"/_fake/faults", "application/json", strings.NewReader(`{"mode":"`+mode+`"}`))
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
}

func (f *fixture) cachePath() string { return filepath.Join(f.dir, enroll.TelemetryCredentialFile) }

// otlpStatus posts an empty OTLP logs export under the credential.
func (f *fixture) otlpStatus(h map[string]string) int {
	f.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/otlp/v1/logs", bytes.NewReader([]byte(`{"resourceLogs":[]}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", h["Authorization"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// @spec: claude-code-telemetry-export#otel-headers-command
func TestNotEnrolledMakesNoRequest(t *testing.T) {
	f := newFixture(t)
	if _, err := f.headers(); !errors.Is(err, enroll.ErrNotEnrolled) {
		t.Fatalf("got %v", err)
	}
	if n := f.fake.IssuedTelemetryCredentials(); n != 0 {
		t.Fatalf("%d credentials issued", n)
	}
}

// @spec: claude-code-telemetry-export#otel-headers-command
func TestNeedsEnrollmentMakesNoRequest(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	if err := queue.New(f.dir).MarkNeedsEnrollment(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.headers(); !errors.Is(err, telemetry.ErrNeedsEnrollment) {
		t.Fatalf("got %v", err)
	}
	if n := f.fake.IssuedTelemetryCredentials(); n != 0 {
		t.Fatalf("%d credentials issued", n)
	}
}

// Every call fetches, even when the cached credential has most of its hour
// left, so each one returned outlives the harness's next refresh.
// @spec: claude-code-telemetry-export#otel-headers-command
func TestEveryCallFetchesAndCaches(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	first, err := f.headers()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first["Authorization"], "Bearer ntc_") || len(first) != 1 {
		t.Fatalf("headers %v", first)
	}
	fi, err := os.Stat(f.cachePath())
	if err != nil {
		t.Fatal(err)
	}
	// Windows has no Unix permission bits to check.
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache mode %v", fi.Mode().Perm())
	}
	f.now = f.now.Add(time.Minute)
	second, err := f.headers()
	if err != nil {
		t.Fatal(err)
	}
	if second["Authorization"] == first["Authorization"] {
		t.Fatal("the second call reused the cached credential")
	}
	if n := f.fake.IssuedTelemetryCredentials(); n != 2 {
		t.Fatalf("%d credentials issued, want 2", n)
	}
	var c map[string]any
	b, _ := os.ReadFile(f.cachePath())
	json.Unmarshal(b, &c)
	if "Bearer "+c["telemetry_credential"].(string) != second["Authorization"] {
		t.Fatal("cache does not hold the latest credential")
	}
	if code := f.otlpStatus(second); code != http.StatusOK {
		t.Fatalf("OTLP under the credential: %d", code)
	}
}

// @spec: claude-code-telemetry-export#otel-headers-command
func TestServerErrorFallsBackToUnexpiredCache(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	first, err := f.headers()
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(59 * time.Minute)
	f.fault(fakeingest.FaultServerError)
	got, err := f.headers()
	if err != nil {
		t.Fatal(err)
	}
	if got["Authorization"] != first["Authorization"] {
		t.Fatal("did not fall back to the cached credential")
	}
	f.now = f.now.Add(time.Minute)
	f.fault(fakeingest.FaultServerError)
	if _, err := f.headers(); !errors.Is(err, telemetry.ErrUnavailable) {
		t.Fatalf("expired cache: got %v", err)
	}
}

// @spec: claude-code-telemetry-export#otel-headers-command
func TestUnreachableWithNoCacheFails(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	f.srv.Close()
	if _, err := f.headers(); !errors.Is(err, telemetry.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
}

// @spec: claude-code-telemetry-export#otel-headers-command
// @spec: device-enrollment#rejected-key-stops-flushing
func TestRejectedKeyFlagsReenrollmentAndDeletesCache(t *testing.T) {
	for _, mode := range []string{fakeingest.FaultUnauthorized, fakeingest.FaultForbidden} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.enroll()
			if _, err := f.headers(); err != nil {
				t.Fatal(err)
			}
			f.fault(mode)
			if _, err := f.headers(); !errors.Is(err, telemetry.ErrKeyRejected) {
				t.Fatalf("got %v", err)
			}
			if _, err := os.Stat(f.cachePath()); !os.IsNotExist(err) {
				t.Fatalf("cache not deleted: %v", err)
			}
			if !queue.New(f.dir).NeedsEnrollment() {
				t.Fatal("re-enrollment not flagged")
			}
		})
	}
}

// @spec: claude-code-telemetry-export#otel-headers-command
func TestLoginDeletesCache(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	if _, err := f.headers(); err != nil {
		t.Fatal(err)
	}
	f.enroll()
	if _, err := os.Stat(f.cachePath()); !os.IsNotExist(err) {
		t.Fatalf("cache survived a new login: %v", err)
	}
}

// @spec: claude-code-telemetry-export#fake-ingest-accepts-otlp
func TestFakeRefusesExpiredOrRevokedCredential(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	h, err := f.headers()
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Hour)
	if code := f.otlpStatus(h); code != http.StatusUnauthorized {
		t.Fatalf("expired credential: %d", code)
	}

	h, err = f.headers()
	if err != nil {
		t.Fatal(err)
	}
	d, _ := enroll.Load(f.dir)
	resp, err := http.Post(f.srv.URL+"/_fake/devices/"+d.DeviceID+"/revoke", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if code := f.otlpStatus(h); code != http.StatusUnauthorized {
		t.Fatalf("revoked device's credential: %d", code)
	}
}
