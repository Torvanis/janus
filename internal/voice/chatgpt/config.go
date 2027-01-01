// Package chatgpt carries a GPT-Live call on a person's own ChatGPT plan.
//
// EXPERIMENTAL. OpenAI does not document this connection for other programs
// and can change or end it at any time. Everything that depends on it is in
// this package: to the rest of Janus the call looks like one to the public
// GPT-Live API (voice.Link carrying the events of /v1/live/sessions), so a
// change at OpenAI makes these calls fail and nothing else.
//
// The plan's route takes the caller's speech only over WebRTC. Janus is that
// WebRTC peer. Events, and the speech of the model, come over a WebSocket
// beside it. Measured on real calls on 2026-12-29:
//
//   - POST <inference>/realtime/calls with the SDP offer and the session
//     answers 201 with the SDP answer, and the call's id in Location;
//   - wss://api.openai.com/v1/live/<id> then carries the events;
//   - the session's instructions are not followed. The same text as a
//     developer message at the start of the conversation is.
package chatgpt

import (
	"errors"
	"fmt"
	"net/http"
)

// Error says at which step a call could not be opened.
type Error struct {
	// Step is create, control, media or start.
	Step string
	// Status is OpenAI's HTTP status, 0 when there was none.
	Status int
	// Code is OpenAI's error code. Its text is left out: it can quote what
	// was sent.
	Code string
	err  error
}

func (e *Error) Error() string {
	return fmt.Sprintf("chatgpt voice: %s failed (HTTP %d, code %q): %v", e.Step, e.Status, e.Code, e.err)
}

func (e *Error) Unwrap() error { return e.err }

// ErrUnsupported is returned by a build that leaves these calls out.
var ErrUnsupported = errors.New("chatgpt voice: not part of this build")

// Config is a call to open.
type Config struct {
	// Client makes the HTTP requests (the gateway's own trust and headers).
	Client *http.Client
	// Header identifies Janus and the person's plan.
	Header http.Header
	// CreateURL makes a call, and ControlURL and its id reach it.
	CreateURL, ControlURL string
	// Start is the public API's session.start event.
	Start []byte
}
