package voice

import "time"

// Steps is no provider's protocol: Janus conducts the call itself. One model
// writes down what the caller says, the person's chat model answers, and
// another model says it. There is no session at a provider, so there is
// nothing to translate; the codec only answers the questions a call asks of
// any protocol.
const Steps Protocol = "steps"

type steps struct{}

var _ Dialogue = steps{}

func (steps) Protocol() Protocol                                   { return Steps }
func (steps) Path(string) string                                   { return "/v1/realtime" }
func (steps) ModelInFirstEvent() bool                              { return false }
func (steps) Update(Rules) []byte                                  { return nil }
func (steps) Client(map[string]any, Rules) (ClientEvent, *Refusal) { return ClientEvent{}, nil }
func (steps) Server([]byte) Event                                  { return Event{} }
func (steps) Finish() []byte                                       { return nil }
func (steps) Finished() bool                                       { return true }
func (steps) Unheard() time.Duration                               { return 0 }
func (steps) Unreported() int                                      { return 0 }
func (steps) ByDuration() bool                                     { return false }
func (steps) Discard() [][]byte                                    { return nil }
func (steps) Hush(string) [][]byte                                 { return nil }
func (steps) Open(Setup) []map[string]any                          { return nil }
func (steps) Hear([]byte) []byte                                   { return nil }
func (steps) Answer(string, string, bool) []map[string]any         { return nil }
func (steps) Due() []map[string]any                                { return nil }
func (steps) Drop(string, string) []map[string]any                 { return nil }
func (steps) Asks() bool                                           { return false }
func (steps) Heard(string, int64) map[string]any                   { return nil }
func (steps) SpeechLag() time.Duration                             { return 0 }

func (steps) Recite(Setup, string) []map[string]any { return nil }
