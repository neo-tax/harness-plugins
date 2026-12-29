// Package adapter holds what every harness adapter shares: the context a
// hook or backfill maps a session in, and how a transcript is recognized
// after it is rewritten.
package adapter

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/neo-tax/harness-plugins/contract"
	"github.com/neo-tax/harness-plugins/internal/gitident"
)

// Context is what an adapter maps one session's transcript in.
type Context struct {
	DeviceID     string
	AgentVersion string
	SessionID    string
	Now          time.Time
	// Git is the working directory's identity at hook time.
	Git gitident.Identity
}

// Envelope is the envelope of an event harness sends for this session, in
// the harness version the transcript records ("" when it records none).
func (c Context) Envelope(harness, version string) contract.Envelope {
	var v *string
	if version != "" {
		v = &version
	}
	return contract.Envelope{
		ContractVersion: contract.Version, DeviceID: c.DeviceID, Harness: harness, HarnessVersion: v,
		AgentVersion: c.AgentVersion, SessionID: c.SessionID, SentAt: c.Now.UTC(),
	}
}

// HeadSize is how much of a transcript FirstLineID reads.
const HeadSize = 4 << 10

// FirstLineID identifies a transcript by its first line, given the file's
// first HeadSize bytes or all of a shorter file, so a reader can tell a
// rewritten transcript from one that grew. It is "" while a short file's
// first line is still being written; a first line longer than HeadSize is
// identified by its first HeadSize bytes.
func FirstLineID(head []byte) string {
	if i := bytes.IndexByte(head, '\n'); i >= 0 {
		head = head[:i+1]
	} else if len(head) < HeadSize {
		return ""
	}
	sum := sha256.Sum256(head)
	return hex.EncodeToString(sum[:8])
}
