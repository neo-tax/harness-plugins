package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/fakeingest"
	"github.com/neo-tax/harness-plugins/internal/gateway"
	"github.com/neo-tax/harness-plugins/internal/queue"
)

type fixture struct {
	t    *testing.T
	fake *fakeingest.Server
	srv  *httptest.Server
	dir  string
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, dir: t.TempDir()}
	f.fake = fakeingest.New(fakeingest.Options{})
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

func (f *fixture) key() (string, error) {
	return gateway.Key(context.Background(), gateway.Options{DataDir: f.dir})
}

func (f *fixture) cachePath() string { return filepath.Join(f.dir, enroll.GatewayKeyFile) }

func (f *fixture) writeCache(key, baseURL string) {
	f.t.Helper()
	b, _ := json.Marshal(map[string]string{"gateway_key": key, "base_url": baseURL})
	if err := os.WriteFile(f.cachePath(), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// @spec: managed-gateway-key#gateway-key-command
// @spec: managed-gateway-key#key-cached-privately
// @spec: managed-gateway-key#fake-ingest-issues-gateway-keys
func TestNoCachedKeyFetchesAndCachesOne(t *testing.T) {
	f := newFixture(t)
	f.enroll()

	key, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	if !f.fake.GatewayKeyLive(key) {
		t.Fatalf("printed a key the fake did not issue")
	}
	info, err := os.Stat(f.cachePath())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("cache mode %v, want 0600", info.Mode().Perm())
	}
}

// @spec: managed-gateway-key#gateway-key-command
// @spec: managed-gateway-key#cached-key-checked-with-openrouter
func TestCachedKeyOpenRouterAcceptsIsReused(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	first, err := f.key()
	if err != nil {
		t.Fatal(err)
	}

	again, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Error("a key OpenRouter accepts must be printed again, not replaced")
	}
	if n := f.fake.IssuedGatewayKeys(); n != 1 {
		t.Errorf("issued %d keys, want 1", n)
	}
}

// @spec: managed-gateway-key#gateway-key-command
// @spec: managed-gateway-key#cached-key-checked-with-openrouter
func TestCachedKeyOpenRouterRejectsIsReplaced(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	first, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	f.fake.DeleteGatewayKey(first)

	again, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	if again == first || !f.fake.GatewayKeyLive(again) {
		t.Error("a key OpenRouter rejects must be replaced with a new one")
	}
}

// @spec: managed-gateway-key#cached-key-checked-with-openrouter
func TestUnreachableOpenRouterKeepsCachedKey(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	first, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(down.Close)
	f.writeCache(first, down.URL)

	again, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	if again != first || f.fake.IssuedGatewayKeys() != 1 {
		t.Error("an OpenRouter that does not answer 401 must keep the cached key")
	}
}

// @spec: managed-gateway-key#cached-key-checked-with-openrouter
func TestHangingOpenRouterKeepsCachedKeyQuickly(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	first, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hanging.Close)
	t.Cleanup(func() { close(release) })
	t.Cleanup(gateway.SetOpenRouterCheckTimeout(100 * time.Millisecond))
	f.writeCache(first, hanging.URL)

	started := time.Now()
	again, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Error("an OpenRouter that never answers must keep the cached key")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("the check held the lock for %s; it must give up on its own short deadline", elapsed)
	}
}

func (f *fixture) fault(mode string) {
	f.t.Helper()
	resp, err := http.Post(f.srv.URL+"/_fake/faults", "application/json", strings.NewReader(`{"mode":"`+mode+`"}`))
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
}

// @spec: managed-gateway-key#refusals-reported
func TestNotEnrolledMakesNoRequest(t *testing.T) {
	f := newFixture(t)
	if _, err := f.key(); !errors.Is(err, enroll.ErrNotEnrolled) {
		t.Fatalf("got %v", err)
	}
	if n := f.fake.IssuedGatewayKeys(); n != 0 {
		t.Fatalf("%d keys issued", n)
	}
}

// @spec: managed-gateway-key#refusals-reported
func TestNeedsEnrollmentMakesNoRequest(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	if err := queue.New(f.dir).MarkNeedsEnrollment(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.key(); !errors.Is(err, gateway.ErrNeedsEnrollment) {
		t.Fatalf("got %v", err)
	}
	if n := f.fake.IssuedGatewayKeys(); n != 0 {
		t.Fatalf("%d keys issued", n)
	}
}

// @spec: managed-gateway-key#refusals-reported
func TestRefusedDeviceKeyFlagsReenrollmentAndDeletesCache(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	first, err := f.key()
	if err != nil {
		t.Fatal(err)
	}
	f.fake.DeleteGatewayKey(first)
	f.fault(fakeingest.FaultUnauthorized)

	if _, err := f.key(); !errors.Is(err, gateway.ErrKeyRejected) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(f.cachePath()); !os.IsNotExist(err) {
		t.Fatalf("cache not deleted: %v", err)
	}
	if !queue.New(f.dir).NeedsEnrollment() {
		t.Fatal("re-enrollment not flagged")
	}
}

// A 403 here means the organization's gateway is off, not that the device
// key was refused, so session events must keep flowing.
// @spec: managed-gateway-key#refusals-reported
func TestGatewayOffLeavesTheDeviceEnrolled(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	f.fault(fakeingest.FaultForbidden)

	if _, err := f.key(); !errors.Is(err, gateway.ErrGatewayOff) {
		t.Fatalf("got %v", err)
	}
	if queue.New(f.dir).NeedsEnrollment() {
		t.Fatal("a gateway that is off must not flag re-enrollment")
	}
}

// @spec: managed-gateway-key#refusals-reported
func TestRateLimitedAndServerErrorsFail(t *testing.T) {
	for mode, want := range map[string]error{
		fakeingest.FaultRateLimited: gateway.ErrRateLimited,
		fakeingest.FaultServerError: gateway.ErrUnavailable,
	} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.enroll()
			f.fault(mode)
			if _, err := f.key(); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}

// @spec: managed-gateway-key#superseded-key-replaced
func TestSupersededRequestUsesTheNewerCachedKey(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	f.fault(fakeingest.FaultConflict)
	waits := 0
	var newer string
	var err error
	key, err := gateway.Key(context.Background(), gateway.Options{DataDir: f.dir, Wait: func(context.Context, time.Duration) error {
		waits++
		if waits == 2 {
			// The overlapping run, which Neo.Tax issued the newer key, takes
			// the lock and caches it.
			if newer, err = f.key(); err != nil {
				t.Error(err)
			}
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if newer == "" || key != newer {
		t.Fatalf("got %q, want the newer run's key %q", key, newer)
	}
}

// @spec: managed-gateway-key#superseded-key-replaced
func TestSupersededRequestWithNoNewerKeyFails(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	f.fault(fakeingest.FaultConflict)
	_, err := gateway.Key(context.Background(), gateway.Options{DataDir: f.dir, Wait: func(context.Context, time.Duration) error { return nil }})
	if !errors.Is(err, gateway.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
}

// @spec: managed-gateway-key#key-cached-privately
func TestLoginDeletesCache(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	if _, err := f.key(); err != nil {
		t.Fatal(err)
	}
	f.enroll()
	if _, err := os.Stat(f.cachePath()); !os.IsNotExist(err) {
		t.Fatalf("cache survived a new login: %v", err)
	}
}

// Two Claude Code sessions starting at once share one fetch: the second
// waits for the first and takes the key it cached, so neither is handed a
// key Neo.Tax has already replaced.
// @spec: managed-gateway-key#one-fetch-at-a-time
func TestConcurrentRunsShareOneFetch(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	const runs = 4
	keys := make(chan string, runs)
	errs := make(chan error, runs)
	for range runs {
		go func() {
			k, err := f.key()
			keys <- k
			errs <- err
		}()
	}
	var first string
	for range runs {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		k := <-keys
		if first == "" {
			first = k
		}
		if k != first {
			t.Errorf("runs printed different keys")
		}
	}
	if n := f.fake.IssuedGatewayKeys(); n != 1 {
		t.Errorf("issued %d keys, want 1", n)
	}
}

// @spec: managed-gateway-key#refusals-reported
func TestGatewayKeyRechecksEnrollmentAfterWaitingForLock(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	other := flock.New(filepath.Join(f.dir, enroll.GatewayKeyLockFile))
	if err := other.Lock(); err != nil {
		t.Fatal(err)
	}
	defer other.Unlock()

	deadline, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx := &lockWaitContext{Context: deadline, waiting: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		_, err := gateway.Key(ctx, gateway.Options{DataDir: f.dir})
		result <- err
	}()
	select {
	case <-ctx.waiting:
	case <-deadline.Done():
		t.Fatal("Gateway key request did not wait for the lock")
	}
	if err := queue.New(f.dir).MarkNeedsEnrollment(); err != nil {
		t.Fatal(err)
	}
	if err := other.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, gateway.ErrNeedsEnrollment) {
		t.Fatalf("got %v, want enrollment required", err)
	}
	if n := f.fake.IssuedGatewayKeys(); n != 0 {
		t.Fatalf("%d keys issued", n)
	}
}

// @spec: managed-gateway-key#key-cached-privately
func TestClaudeCodeEnrollmentWaitsForGatewayKeyLock(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	original, err := enroll.Load(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	other := flock.New(filepath.Join(f.dir, enroll.GatewayKeyLockFile))
	if err := other.Lock(); err != nil {
		t.Fatal(err)
	}
	defer other.Unlock()

	options := enroll.Options{
		DataDir: f.dir, Server: f.srv.URL, Token: "et", Email: "new@example.com",
		Harness: "claude-code", AgentVersion: "test",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := enroll.Login(ctx, options); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "wait for the Gateway key lock") {
		t.Fatalf("enrollment did not wait for the Gateway key lock: %v", err)
	}
	if current, err := enroll.Load(f.dir); err != nil || current.DeviceID != original.DeviceID {
		t.Fatalf("the stored device changed while the Gateway key lock was held: %v", err)
	}
	if err := other.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := enroll.Login(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if current, err := enroll.Load(f.dir); err != nil || current.DeviceID == original.DeviceID || current.Email != "new@example.com" {
		t.Fatalf("the new enrollment was not stored after releasing the lock: %v", err)
	}
}

// flock calls Done once its first lock attempt finds the lock held.
type lockWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *lockWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// @spec: managed-gateway-key#one-fetch-at-a-time
func TestLockHeldByAnotherRunTimesOut(t *testing.T) {
	f := newFixture(t)
	f.enroll()
	other := flock.New(filepath.Join(f.dir, enroll.GatewayKeyLockFile))
	if err := other.Lock(); err != nil {
		t.Fatal(err)
	}
	defer other.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := gateway.Key(ctx, gateway.Options{DataDir: f.dir})
	if !errors.Is(err, gateway.ErrUnavailable) || !strings.Contains(err.Error(), "held its lock too long") {
		t.Fatalf("got %v", err)
	}
}

// @spec: managed-gateway-key#one-fetch-at-a-time
func TestLockThatCannotBeOpenedIsReportedAsSuch(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs file permissions that refuse the current user")
	}
	f := newFixture(t)
	f.enroll()
	if err := os.Chmod(filepath.Join(f.dir, enroll.GatewayKeyLockFile), 0o000); err != nil {
		t.Fatal(err)
	}
	_, err := f.key()
	if !errors.Is(err, gateway.ErrUnavailable) || !strings.Contains(err.Error(), "could not take") {
		t.Fatalf("got %v", err)
	}
}
