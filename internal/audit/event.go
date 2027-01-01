package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Results of an action.
const (
	// ResultRequested is recorded before a Required action runs; its outcome follows with the
	// same request ID.
	ResultRequested = "requested"
	ResultOK        = "ok"
	ResultDenied    = "denied"
	ResultFailed    = "failed"
)

// Event is what a caller records. It has no free text on purpose: job commands, environments,
// tokens and output must never reach the log, so there is no field to put them in.
type Event struct {
	Actor      string `json:"actor,omitempty"`
	Role       string `json:"role,omitempty"`
	AuthMethod string `json:"auth,omitempty"`   // how the actor signed in, such as "token" or "none"
	Source     string `json:"source,omitempty"` // peer address
	Action     string `json:"action,omitempty"`
	Result     string `json:"result,omitempty"`
	RequestID  string `json:"request_id,omitempty"`

	Targets []Target `json:"targets,omitempty"`
	// TargetsOmitted counts the targets beyond the cap of 1,000.
	TargetsOmitted int `json:"targets_omitted,omitempty"`

	// Command stands in for a job's command, which can contain passwords.
	Command *CommandDigest `json:"command,omitempty"`
}

// Target is what an action was done to.
type Target struct {
	Kind string `json:"kind"` // "job", "node", "account", "reservation", ...
	ID   string `json:"id"`
}

// CommandDigest identifies a command without storing it. The hash is not salted, so a short or
// guessable command, including a weak password in it, can be found by trying candidates.
type CommandDigest struct {
	SHA256 string `json:"sha256"`
	Length int    `json:"length"`
}

// HashCommand returns the digest of a command.
func HashCommand(command string) *CommandDigest {
	sum := sha256.Sum256([]byte(command))
	return &CommandDigest{SHA256: hex.EncodeToString(sum[:]), Length: len(command)}
}

// Entry is one line of the log, without its own hash.
type Entry struct {
	Version int       `json:"v"`
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Event
	// Recovery is set on the record written after a crash or a failed write.
	Recovery *Recovery `json:"recovery,omitempty"`
	// Pruned is set on the record written before retention removes a file.
	Pruned *Pruned `json:"pruned,omitempty"`
	Prev   string  `json:"prev"` // hash of the line before
}

// Recovery says what was found at the end of the log.
type Recovery struct {
	// Torn lists the incomplete lines left in place just before this record.
	Torn []TornLine `json:"torn,omitempty"`
}

// TornLine identifies an incomplete line, so that it cannot be edited unnoticed.
type TornLine struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// Pruned names the last record of a file that retention removed.
type Pruned struct {
	ThroughSeq  uint64 `json:"through_seq"`
	ThroughHash string `json:"through_hash"`
}

// Caps, in bytes, on the strings of an event.
const (
	maxName    = 128 // actor, source, request ID
	maxWord    = 64  // role, sign-in method, action, result, target kind
	maxID      = 256
	maxTargets = 1000
)

// clean returns a copy of the event that is safe to write and bounded in size.
func (e Event) clean() Event {
	e.Actor = cleanString(e.Actor, maxName)
	e.Role = cleanString(e.Role, maxWord)
	e.AuthMethod = cleanString(e.AuthMethod, maxWord)
	e.Source = cleanString(e.Source, maxName)
	e.Action = cleanString(e.Action, maxWord)
	e.Result = cleanString(e.Result, maxWord)
	e.RequestID = cleanString(e.RequestID, maxName)

	e.TargetsOmitted = max(e.TargetsOmitted, 0)
	if n := len(e.Targets) - maxTargets; n > 0 {
		e.Targets, e.TargetsOmitted = e.Targets[:maxTargets], e.TargetsOmitted+n
	}
	if len(e.Targets) > 0 {
		targets := make([]Target, len(e.Targets))
		for i, t := range e.Targets {
			targets[i] = Target{cleanString(t.Kind, maxWord), cleanString(t.ID, maxID)}
		}
		e.Targets = targets
	}
	if e.Command != nil {
		d := *e.Command
		// Anything that is not a hash is dropped, so this field cannot carry the command.
		if b, err := hex.DecodeString(d.SHA256); err != nil || len(b) != sha256.Size {
			d.SHA256 = ""
		}
		e.Command = &d
	}
	return e
}

// cleanString replaces everything that could forge a line or rewrite a terminal (control and
// format characters, line separators, invalid UTF-8) and cuts the result to n bytes.
func cleanString(s string, n int) string {
	// Bound the work first; a rune is at most four bytes.
	if len(s) > n+utf8.UTFMax {
		s = s[:n+utf8.UTFMax]
	}
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsGraphic(r) {
			return '?'
		}
		return r
	}, s)
	if len(s) > n {
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	return s
}
