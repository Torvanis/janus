package store

import (
	"fmt"
	"slices"
	"strings"
)

// voiceStepsMigration adds what a voice made of steps needs (speech to text,
// the chat model, text to speech): which call a request belongs to, because
// such a call is many requests, and how long a person may pause
// (voicePauseMigration). Additive. The index is usageIndexesMigration's.
var voiceStepsMigration = migration{name: "0115_voice_steps", stmt: []string{
	`ALTER TABLE usage_event ADD COLUMN voice_call_id TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE usage_event DROP COLUMN voice_call_id`,
}}

var voicePauseMigration = migration{name: "0113_chat_voice_pause", stmt: []string{
	`ALTER TABLE chat_user_setting ADD COLUMN voice_pause TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE chat_user_setting DROP COLUMN voice_pause`,
}}

// ChatVoiceSteps is a voice for calls in Chat that an administrator puts
// together: one model writes down what the person says, the person's own chat
// model answers, and another model reads the answer aloud.
type ChatVoiceSteps struct {
	ID string `json:"id"`
	// Name is what people see in the list of voices.
	Name string `json:"name"`
	// Listen and Speak are the speech-to-text and text-to-speech models, by
	// public name.
	Listen string `json:"listen"`
	Speak  string `json:"speak"`
	// Voice is how it sounds until a person picks another one of Voices.
	Voice string `json:"voice"`
	// Voices are the voices the text-to-speech model offers, as it said when
	// this was saved. Read-only.
	Voices []string `json:"voices"`
	// Live says whether the speech-to-text model gets speech while it is
	// said: ChatVoiceLiveOn, ChatVoiceLiveOff, or "" to go by the model.
	Live string `json:"live"`
}

// ChatVoiceSteps.Live.
const (
	ChatVoiceLiveOn  = "on"
	ChatVoiceLiveOff = "off"
)

// chatVoiceStepsPrefix marks these voices where a voice model is named.
const chatVoiceStepsPrefix = "steps:"

// Ref names the voice where a voice model is named (the default, a person's
// choice, a message).
func (v ChatVoiceSteps) Ref() string { return chatVoiceStepsPrefix + v.ID }

// IsChatVoiceSteps reports whether a voice model's name is one of these.
func IsChatVoiceSteps(name string) bool { return strings.HasPrefix(name, chatVoiceStepsPrefix) }

// ChatVoicePauses are how long a person may pause before they get an answer
// ("" = normal).
var ChatVoicePauses = []string{"", "short", "long"}

// StepsVoice finds a voice by its Ref, nil when there is none.
func (c ChatAdminSettings) StepsVoice(ref string) *ChatVoiceSteps {
	for i := range c.VoiceSteps {
		if c.VoiceSteps[i].Ref() == ref {
			return &c.VoiceSteps[i]
		}
	}
	return nil
}

const (
	chatVoiceStepsMax = 20
	chatVoicesMax     = 200
)

func (c *ChatAdminSettings) validateVoiceSteps() error {
	bad := func(format string, args ...any) error {
		return &ValidationError{Field: "voice_steps", Message: fmt.Sprintf(format, args...)}
	}
	if len(c.VoiceSteps) > chatVoiceStepsMax {
		return bad("at most %d voices can be put together", chatVoiceStepsMax)
	}
	out := make([]ChatVoiceSteps, 0, len(c.VoiceSteps))
	names := map[string]bool{}
	for _, v := range c.VoiceSteps {
		v.ID, v.Name = strings.TrimSpace(v.ID), strings.TrimSpace(v.Name)
		v.Listen, v.Speak, v.Voice = strings.TrimSpace(v.Listen), strings.TrimSpace(v.Speak), strings.TrimSpace(v.Voice)
		if v.ID == "" {
			v.ID = NewID()
		}
		same := func(o ChatVoiceSteps) bool { return o.ID == v.ID }
		switch key := strings.ToLower(v.Name); {
		case v.Name == "":
			return bad("give the voice a name")
		case len(v.Name) > 60:
			return bad("a voice's name is limited to 60 characters")
		case names[key]:
			return bad("two voices are called %s", v.Name)
		case v.Listen == "":
			return bad("choose the speech-to-text model of %s", v.Name)
		case v.Speak == "":
			return bad("choose the text-to-speech model of %s", v.Name)
		case len(v.ID) > 64 || slices.ContainsFunc(out, same):
			return bad("%s is there twice", v.Name)
		case len(v.Voice) > 200:
			return bad("that voice name is too long")
		case v.Live != "" && v.Live != ChatVoiceLiveOn && v.Live != ChatVoiceLiveOff:
			return bad("live must be on, off or empty")
		default:
			names[key] = true
		}
		v.Voices = cleanIDs(v.Voices)
		v.Voices = v.Voices[:min(len(v.Voices), chatVoicesMax)]
		out = append(out, v)
	}
	c.VoiceSteps = out
	return nil
}
