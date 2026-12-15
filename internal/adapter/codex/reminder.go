package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/queue"
)

// reminderFile records when the engineer was last reminded to enroll; its
// modification time is all that is read.
const reminderFile = "enroll-reminder"

// reminderInterval is how long the engineer goes between reminders.
const reminderInterval = 24 * time.Hour

// EnrollmentReminder is the SessionStart output that tells an engineer on
// a device that cannot send to run command, or nil when the device is
// enrolled and its key accepted, or was reminded within the last day. A
// device cannot send before it enrolls, or after Neo.Tax rejects its key. Codex shows a SessionStart hook's
// systemMessage to the engineer and not to the model. With hooks an admin
// deployed and no plugin, this is the only way the engineer learns to
// enroll.
//
// @spec: codex-adapter#enrollment-without-plugin
func EnrollmentReminder(dataDir, command string, now time.Time) []byte {
	if _, err := enroll.Load(dataDir); err == nil && !queue.New(dataDir).NeedsEnrollment() {
		return nil
	}
	path := filepath.Join(dataDir, reminderFile)
	if fi, err := os.Stat(path); err == nil && now.Sub(fi.ModTime()) < reminderInterval {
		return nil
	}
	// Remind only when the reminder can be recorded, so a data directory
	// the agent cannot write never reminds on every session.
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		return nil
	}
	if err := os.Chtimes(path, now, now); err != nil {
		return nil
	}
	b, _ := json.Marshal(struct {
		SystemMessage string `json:"systemMessage"`
	}{"Neo.Tax isn't receiving this machine's Codex session metadata. To enroll, run this in a terminal: " + command})
	return b
}
