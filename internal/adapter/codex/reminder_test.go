package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/queue"
)

// Until the device enrolls, SessionStart reminds the engineer how to enroll,
// at most once a day; an enrolled device is never reminded.
// @spec: codex-adapter#enrollment-without-plugin
func TestEnrollmentReminder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data") // not created yet, as on a fresh device
	cmd := `"/opt/neo tax/neo-tax-agent" login --harness codex`
	day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	out := EnrollmentReminder(dir, cmd, day)
	var msg struct {
		SystemMessage string `json:"systemMessage"`
	}
	if err := json.Unmarshal(out, &msg); err != nil || !strings.Contains(msg.SystemMessage, cmd) {
		t.Fatalf("first reminder %q: %v", out, err)
	}
	if out := EnrollmentReminder(dir, cmd, day.Add(23*time.Hour)); out != nil {
		t.Fatalf("reminded twice in a day: %q", out)
	}
	if out := EnrollmentReminder(dir, cmd, day.Add(25*time.Hour)); out == nil {
		t.Fatal("not reminded the next day")
	}

	// Once enrolled, never.
	os.WriteFile(filepath.Join(dir, enroll.DeviceFile), []byte(`{"device_id":"d","device_key":"k"}`), 0o600)
	if out := EnrollmentReminder(dir, cmd, day.Add(72*time.Hour)); out != nil {
		t.Fatalf("enrolled device reminded: %q", out)
	}

	// Until Neo.Tax rejects its device key: then the device must enroll
	// again, and nothing else tells the engineer.
	if err := queue.New(dir).MarkNeedsEnrollment(); err != nil {
		t.Fatal(err)
	}
	if out := EnrollmentReminder(dir, cmd, day.Add(96*time.Hour)); out == nil {
		t.Fatal("device whose key was rejected not reminded")
	}
}
