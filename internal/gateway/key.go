// Package gateway obtains the device's Gateway key, the key Claude Code calls
// models through its organization's Managed gateway with. Claude Code runs
// the agent's gateway-key command as its apiKeyHelper; nothing here runs in
// the background.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/ingest"
	"github.com/neo-tax/harness-plugins/internal/queue"
)

var (
	// ErrNeedsEnrollment means a refused device key has stopped this device
	// until it enrolls again, so no key is requested.
	ErrNeedsEnrollment = errors.New("this device must enroll again; run neo-tax:login")
	// ErrKeyRejected means Neo.Tax refused the device key just now.
	ErrKeyRejected = errors.New("Neo.Tax refused this device's key; run neo-tax:login")
	// ErrGatewayOff means the organization's Managed gateway is not on.
	ErrGatewayOff = errors.New("the Managed gateway is not on for this organization")
	// ErrRateLimited means the device has been issued too many keys lately.
	ErrRateLimited = errors.New("Neo.Tax has issued this device too many Gateway keys; try again later")
	// ErrUnavailable means Neo.Tax could not issue a key.
	ErrUnavailable = errors.New("Neo.Tax could not issue a Gateway key")
)

// lockFile serializes gateway-key runs on one device.
const lockFile = "gateway-key.lock"

// supersededPolls is how many times, a supersededPoll apart, a request
// answered 409 looks for the key the overlapping request caches.
const (
	supersededPolls = 10
	supersededPoll  = 300 * time.Millisecond
)

// Options configures one Key call.
type Options struct {
	DataDir string
	HTTP    *http.Client
	// Wait pauses between looks for a newer request's key. Defaults to a
	// sleep that ends early when ctx does.
	Wait func(ctx context.Context, d time.Duration) error
}

// cached is the Gateway key file's contents.
type cached struct {
	GatewayKey string `json:"gateway_key"`
	BaseURL    string `json:"base_url"`
}

// Key returns the device's Gateway key: the cached one while OpenRouter
// accepts it, else a new one from Neo.Tax, which it caches.
//
// Its errors never carry the device key or a Gateway key.
//
// @spec: managed-gateway-key#gateway-key-command
// @spec: managed-gateway-key#refusals-reported
func Key(ctx context.Context, o Options) (string, error) {
	if o.Wait == nil {
		o.Wait = sleep
	}
	client, err := enroll.Client(o.DataDir, o.HTTP)
	if err != nil {
		return "", err
	}
	q := queue.New(o.DataDir)
	if q.NeedsEnrollment() {
		return "", ErrNeedsEnrollment
	}
	// One run at a time from here, so a run that starts while another is
	// fetching reads the key that one caches instead of fetching its own,
	// which would make Neo.Tax delete the first.
	// @spec: managed-gateway-key#one-fetch-at-a-time
	lock := flock.New(filepath.Join(o.DataDir, lockFile))
	locked, err := lock.TryLockContext(ctx, 50*time.Millisecond)
	switch {
	case (err == nil && !locked) || errors.Is(err, context.DeadlineExceeded):
		return "", fmt.Errorf("%w: another gateway-key run held its lock too long", ErrUnavailable)
	case err != nil:
		return "", fmt.Errorf("%w: could not take the gateway-key lock", ErrUnavailable)
	}
	defer lock.Unlock()
	stale, ok := load(o.DataDir)
	if ok && !rejectedByOpenRouter(ctx, o.HTTP, stale) {
		return stale.GatewayKey, nil
	}

	resp, err := client.GatewayKey(ctx)
	if err == nil {
		// A cache that cannot be written costs only a fetch on the next run;
		// the key just issued is still good.
		save(o.DataDir, cached{GatewayKey: resp.GatewayKey, BaseURL: resp.BaseURL})
		return resp.GatewayKey, nil
	}
	var se *ingest.StatusError
	if !errors.As(err, &se) {
		return "", fmt.Errorf("%w: %s", ErrUnavailable, errorClass(err))
	}
	switch se.Code {
	case http.StatusUnauthorized:
		os.Remove(path(o.DataDir))
		if err := q.MarkNeedsEnrollment(); err != nil {
			return "", err
		}
		return "", ErrKeyRejected
	case http.StatusForbidden:
		return "", ErrGatewayOff
	case http.StatusTooManyRequests:
		return "", ErrRateLimited
	case http.StatusConflict:
		// The run that was issued the newer key needs the lock to cache it.
		lock.Unlock()
		return awaitNewerKey(ctx, o, stale.GatewayKey)
	default:
		return "", fmt.Errorf("%w: %s", ErrUnavailable, errorClass(err))
	}
}

// awaitNewerKey returns the key an overlapping request on this device caches.
// Neo.Tax answered this request 409 because it issued that request a newer
// key, deleting this one's, so the newer key is the device's only live key.
//
// @spec: managed-gateway-key#superseded-key-replaced
func awaitNewerKey(ctx context.Context, o Options, stale string) (string, error) {
	for range supersededPolls {
		if err := o.Wait(ctx, supersededPoll); err != nil {
			break
		}
		if c, ok := load(o.DataDir); ok && c.GatewayKey != stale {
			return c.GatewayKey, nil
		}
	}
	return "", fmt.Errorf("%w: a newer request on this device was issued a key that never arrived", ErrUnavailable)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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

// openRouterCheckTimeout bounds the key check, which runs under the device's
// gateway-key lock: a slow OpenRouter must not hold the lock long enough for
// queued runs to miss their own deadline.
var openRouterCheckTimeout = 3 * time.Second

// rejectedByOpenRouter reports whether OpenRouter answers 401 for the key.
// Any other answer, or none, keeps it: an outage must not make the device
// churn keys against Neo.Tax's per-device rate limit.
//
// @spec: managed-gateway-key#cached-key-checked-with-openrouter
func rejectedByOpenRouter(ctx context.Context, hc *http.Client, c cached) bool {
	if hc == nil {
		hc = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, openRouterCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.BaseURL, "/")+"/v1/key", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+c.GatewayKey)
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode == http.StatusUnauthorized
}

func load(dataDir string) (cached, bool) {
	var c cached
	b, err := os.ReadFile(path(dataDir))
	if err != nil || json.Unmarshal(b, &c) != nil || c.GatewayKey == "" || c.BaseURL == "" {
		return cached{}, false
	}
	return c, true
}

func path(dataDir string) string { return filepath.Join(dataDir, enroll.GatewayKeyFile) }

// save writes the cache readable only by the owning user. Each call writes
// its own temporary file, since several harness processes may fetch at once;
// the last rename wins.
//
// @spec: managed-gateway-key#key-cached-privately
func save(dataDir string, c cached) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dataDir, ".gateway-key-*")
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
