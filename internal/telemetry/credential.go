// Package telemetry obtains the telemetry credential a harness's own OTLP
// exporter authenticates with, so its telemetry is attributed to this
// device. The harness runs the agent's otel-headers command on its own
// schedule (Claude Code's otelHeadersHelper, Codex's [otel] headers_helper);
// nothing here runs in the background.
package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/ingest"
	"github.com/neo-tax/harness-plugins/internal/queue"
)

var (
	// ErrNeedsEnrollment means a 401 or 403 has stopped this device until it
	// enrolls again, so no credential is requested.
	ErrNeedsEnrollment = errors.New("this device must enroll again; run neo-tax:login")
	// ErrKeyRejected means Neo.Tax refused the device key just now.
	ErrKeyRejected = errors.New("Neo.Tax refused this device's key; run neo-tax:login")
	// ErrUnavailable means Neo.Tax could not issue a credential and none
	// cached is still unexpired.
	ErrUnavailable = errors.New("Neo.Tax could not issue a telemetry credential and none cached is unexpired")
)

// Options configures one Headers call.
type Options struct {
	DataDir string
	HTTP    *http.Client
	Now     func() time.Time
}

// cached is the telemetry credential file's contents.
type cached struct {
	TelemetryCredential string    `json:"telemetry_credential"`
	ExpiresAt           time.Time `json:"expires_at"`
}

// Headers returns the HTTP headers the harness's OTLP exporter sends: an
// Authorization header holding a bearer telemetry credential. It asks
// Neo.Tax for a new credential on every call, so each one it returns has
// its full lifetime ahead of it and outlives the harness's next refresh,
// and caches it. When Neo.Tax cannot be reached, it returns the cached
// credential if that has not expired.
//
// Its errors never carry the device key or a credential.
//
// @spec: claude-code-telemetry-export#otel-headers-command
func Headers(ctx context.Context, o Options) (map[string]string, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	client, err := enroll.Client(o.DataDir, o.HTTP)
	if err != nil {
		return nil, err
	}
	q := queue.New(o.DataDir)
	if q.NeedsEnrollment() {
		return nil, ErrNeedsEnrollment
	}

	resp, err := client.TelemetryCredential(ctx)
	var se *ingest.StatusError
	switch {
	case err == nil:
		// A cache that cannot be written costs only the fallback; the
		// credential just issued is still good.
		save(o.DataDir, cached{TelemetryCredential: resp.TelemetryCredential, ExpiresAt: resp.ExpiresAt})
		return header(resp.TelemetryCredential), nil
	case errors.As(err, &se) && se.IsAuth():
		os.Remove(path(o.DataDir))
		if err := q.MarkNeedsEnrollment(); err != nil {
			return nil, err
		}
		return nil, ErrKeyRejected
	}
	if c, ok := load(o.DataDir); ok && o.Now().Before(c.ExpiresAt) {
		return header(c.TelemetryCredential), nil
	}
	return nil, fmt.Errorf("%w: %s", ErrUnavailable, errorClass(err))
}

func header(credential string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + credential}
}

// errorClass names why the request failed without echoing anything the
// server or network returned beyond a status code.
func errorClass(err error) string {
	var se *ingest.StatusError
	switch {
	case errors.As(err, &se):
		return fmt.Sprintf("HTTP %d", se.Code)
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	default:
		return "request failed"
	}
}

func path(dataDir string) string { return filepath.Join(dataDir, enroll.TelemetryCredentialFile) }

func load(dataDir string) (cached, bool) {
	var c cached
	b, err := os.ReadFile(path(dataDir))
	if err != nil || json.Unmarshal(b, &c) != nil || c.TelemetryCredential == "" {
		return cached{}, false
	}
	return c, true
}

// save writes the cache readable only by the owning user. Each call writes
// its own temporary file, since several harness processes may refresh at
// once; the last rename wins, and any of their credentials is good.
func save(dataDir string, c cached) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dataDir, ".telemetry-credential-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path(dataDir))
}
