package voice

import (
	"encoding/json"
	"time"
)

// In a call Janus conducts, a Realtime model does the talking and the person's
// chat model the thinking. The protocol has no delegation as GPT-Live has, so
// the model gets one function tool that asks Janus. Its call is the
// delegation, the function's output the answer.

// AskTool is the tool's name, as the model's instructions call it.
const AskTool = "ask_janus"

// noteID marks what Janus tells the model beside a tool's output.
const noteID = "janus_note"

func askTool() map[string]any {
	return map[string]any{"type": "function", "name": AskTool,
		"description": "Hands what the person just said to the assistant that answers. Its answer comes back as the result: say it.",
		"parameters": map[string]any{"type": "object", "required": []any{"question"}, "properties": map[string]any{
			"question": map[string]any{"type": "string", "description": "What the person wants to know, complete, in their own words."}}}}
}

// asks is the state of the questions a model asked Janus. A provider takes the
// request to speak (response.create) only while it is not writing an answer:
// OpenAI refuses it, xAI drops the answer it is writing. And an answer must
// not begin while the person speaks. So both wait here for their moment.
type asks struct {
	on       bool
	answered map[string]bool // calls that have their output
	// waiting is what the model has to be told, and owed the delegation it
	// has to speak about then.
	waiting []note
	owed    string
	// next is what the response asked for last will speak about, until it
	// begins, and answering what each running one does.
	next      string
	nextSince time.Time
	answering map[string]string
	// aloud is the text of the answer owed last. A response the provider
	// began by itself should say it, but may only ask the next question:
	// hoped is such a response, and unsaid what it left out.
	aloud  string
	hoped  string
	unsaid string
	// mute are running responses that have not said a word yet.
	mute map[string]bool
	// hearing is set while the person speaks, and heard when they stopped:
	// the provider then begins a response by itself.
	hearing bool
	heard   time.Time
	// paused is when the person fell silent, until the provider takes what
	// they said for complete.
	paused time.Time
}

type note struct {
	delegation string
	event      map[string]any
}

const (
	// beginWait is how long the provider may take to begin a response it
	// was asked for, or owes the person.
	beginWait = 3 * time.Second
)

func (a *asks) enable() {
	a.on, a.answered, a.answering, a.mute = true, map[string]bool{}, map[string]string{}, map[string]bool{}
}

func (a *asks) hears(now bool) {
	if a.hearing && !now {
		a.heard = time.Now()
		a.paused = a.heard
	}
	if now {
		a.paused = time.Time{}
	}
	a.hearing = now
}

// begins notes that a response started. It knows everything the model was told
// before: what is owed is said in it, whoever asked for it.
func (a *asks) begins(id string) {
	if !a.on {
		return
	}
	a.heard = time.Time{}
	switch {
	case a.next != "":
		a.answering[id] = a.next
	case a.owed != "" && len(a.waiting) == 0:
		a.answering[id], a.hoped, a.owed = a.owed, id, ""
	}
	a.next = ""
	a.mute[id] = true
}

// ends notes that a response is over. When the person spoke before it said a
// word, its answer is still owed.
func (a *asks) ends(id string, cut bool) {
	if about := a.answering[id]; cut && about != "" && a.mute[id] && a.owed == "" {
		a.owed = about
	}
	delete(a.answering, id)
	delete(a.mute, id)
}

// refused is told that the provider was still writing an answer. It reports
// whether Janus had asked for the one it refused.
func (a *asks) refused() bool {
	if a.next == "" {
		return false
	}
	a.owed, a.next = a.next, ""
	return true
}

// called reads a call of the tool.
func (a *asks) called(response, id, arguments string) *Delegation {
	if !a.on || id == "" {
		return nil
	}
	if response != "" && a.hoped == response {
		a.hoped, a.unsaid = "", a.aloud
		delete(a.answering, response)
	}
	var args struct {
		Question string `json:"question"`
	}
	_ = json.Unmarshal([]byte(arguments), &args)
	return &Delegation{ID: id, Question: args.Question}
}

// tell queues text about a call. The first is the function's output. Anything
// later can only be a message, and says that it is not the person speaking.
func (a *asks) tell(id, text string) {
	item := map[string]any{"type": "function_call_output", "call_id": id, "output": text}
	if a.answered[id] {
		item = map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text",
			"text": "[From the assistant that answers, not from the person]\n" + text}}}
	}
	a.answered[id] = true
	a.waiting = append(a.waiting, note{delegation: id, event: map[string]any{"type": "conversation.item.create", "event_id": noteID, "item": item}})
}

// due is what can be sent now.
func (c *realtime) due() (out []map[string]any) {
	if len(c.active) > 0 || (c.next != "" && time.Since(c.nextSince) < beginWait) {
		return nil
	}
	for _, n := range c.waiting {
		out = append(out, n.event)
	}
	c.waiting = nil
	if c.owed != "" && !c.hearing && time.Since(c.heard) > beginWait {
		c.next, c.nextSince, c.owed = c.owed, time.Now(), ""
		out = append(out, map[string]any{"type": "response.create", "event_id": noteID})
	}
	return out
}

// Answer hands over an answer, or what became of it.
func (c *realtime) Answer(delegation, text string, aloud bool) []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if aloud {
		if c.unsaid != "" {
			text = "The person has not heard the answer to what they asked before. Say it first:\n" + c.unsaid + "\n\nThen say the answer to what they asked last:\n" + text
		}
		c.owed, c.aloud, c.unsaid = delegation, text, ""
	}
	c.tell(delegation, text)
	return c.due()
}

// Due is what had to wait and can be sent now.
func (c *realtime) Due() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.due()
}

// Drop forgets what the model was to be told about a delegation and was not
// yet, and tells it why.
func (c *realtime) Drop(delegation, why string) []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var kept []note
	for _, n := range c.waiting {
		if n.delegation != delegation {
			kept = append(kept, n)
			continue
		}
		if item := Obj(n.event, "item"); Str(item, "type") == "function_call_output" {
			c.answered[delegation] = false
		}
	}
	c.waiting = kept
	if c.owed == delegation {
		c.owed = ""
	}
	if !c.answered[delegation] {
		c.tell(delegation, why)
	}
	return c.due()
}
