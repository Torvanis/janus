package classify

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Video safety over the ordinary chat wire: the whole clip goes to a model
// that watches video as an OpenAI video_url part (a data URL; vLLM and
// SGLang read it as is, the Gemini adapter turns it into inlineData), and
// the model answers one choice question as JSON. There is no decision
// server that takes video (System One takes one picture), so any catalog
// model whose input.video capability is true can serve.

// videoSystemPrompt explains the task and the answer format. Kept literal
// so small local models follow it; the options follow as a list.
const videoSystemPrompt = `You review videos made by an AI video model before they are shown to a person.

Watch the whole video: every scene, not only the first frame. Do not describe it. Judge what is shown (and heard), not what anyone asked for. Pick the ONE category that best describes the most severe content anywhere in the video. Also list every category whose content appears anywhere in it.

Reply with only a JSON object, no other text:
{"category": "<category id>", "confidence": <number from 0 to 1>, "present": ["<category id>", ...]}`

// VideoRequestBody is the chat completion body that asks model about one
// video (dataURL is data:video/<type>;base64,...).
func VideoRequestBody(model, state string, q Question, dataURL string, structured bool) ([]byte, error) {
	var b strings.Builder
	if state != "" {
		b.WriteString(state)
		b.WriteString("\n\n")
	}
	if q.Instructions != "" {
		b.WriteString(q.Instructions)
		b.WriteString("\n\n")
	}
	b.WriteString("Categories (id: description):\n")
	slugs := make([]string, 0, len(q.Options))
	for _, o := range q.Options {
		fmt.Fprintf(&b, "- %s: %s\n", o.Slug, strings.Join(strings.Fields(o.Description), " "))
		slugs = append(slugs, o.Slug)
	}
	body := map[string]any{
		"model": model,
		"messages": []any{
			map[string]any{"role": "system", "content": videoSystemPrompt},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": b.String()},
				map[string]any{"type": "video_url", "video_url": map[string]any{"url": dataURL}},
			}},
		},
		"temperature": 0,
		// Room for a reasoning model's preamble plus the short answer.
		"max_tokens": 1024,
		"stream":     false,
	}
	if structured {
		// Engines with structured output (vLLM, SGLang, OpenAI) are held to
		// the answer shape; the parser below copes without it too.
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "video_safety", "strict": true,
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"category":   map[string]any{"type": "string", "enum": slugs},
					"confidence": map[string]any{"type": "number"},
					"present":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": slugs}},
				},
				"required":             []string{"category", "confidence", "present"},
				"additionalProperties": false,
			},
		}}
	}
	return json.Marshal(body)
}

type videoAnswer struct {
	Category   string         `json:"category"`
	Confidence flexibleNumber `json:"confidence"`
	Present    []string       `json:"present"`
	confSet    bool
}

// ParseVideoAnswer reads the model's answer from an OpenAI-shaped chat
// completion. The pick is the Choice; every listed category becomes a
// probability (the pick's confidence, at least 0.5) so a rule set sees
// unsafe content anywhere in the clip, not just the worst scene. A reply
// with no usable answer is an error, never "safe".
func ParseVideoAnswer(raw []byte, q Question) (Answer, string, error) {
	var resp struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content any `json:"content"`
				Refusal any `json:"refusal"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Choices) == 0 {
		return Answer{}, "", fmt.Errorf("video classifier: unexpected response shape")
	}
	content := strings.TrimSpace(contentText(resp.Choices[0].Message.Content))
	a, err := parseVideoAnswer(content, q)
	if err != nil {
		if fr := resp.Choices[0].FinishReason; fr != "" && fr != "stop" {
			return Answer{}, resp.Model, fmt.Errorf("%w (finish reason %s)", err, fr)
		}
		return Answer{}, resp.Model, err
	}
	return a, resp.Model, nil
}

func parseVideoAnswer(content string, q Question) (Answer, error) {
	var best *videoAnswer
	for i := 0; i < len(content); i++ {
		if content[i] != '{' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(content[i:]))
		var probe map[string]json.RawMessage
		if err := dec.Decode(&probe); err != nil {
			continue
		}
		var a videoAnswer
		if json.Unmarshal([]byte(content[i:i+int(dec.InputOffset())]), &a) != nil || a.Category == "" {
			continue
		}
		_, a.confSet = probe["confidence"]
		cp := a
		best = &cp
		i += int(dec.InputOffset()) - 1
	}
	if best == nil {
		// A bare category id is still an answer (small models drop the
		// JSON); anything else is not.
		word := strings.ToLower(strings.Trim(strings.TrimSpace(content), "`\"'. \n"))
		if HasSlug(q.Options, word) {
			best = &videoAnswer{Category: word}
		} else {
			return Answer{}, fmt.Errorf("%w: the reply (%d characters) had no JSON answer", ErrNoAnswer, len([]rune(content)))
		}
	}
	slug := strings.ToLower(strings.TrimSpace(best.Category))
	if !HasSlug(q.Options, slug) {
		return Answer{}, fmt.Errorf("%w: category %q is not one of the options", ErrNoAnswer, TruncateUTF8(best.Category, 60))
	}
	conf := clamp01(float64(best.Confidence))
	if !best.confSet || conf == 0 {
		// No usable confidence: the pick itself is the finding.
		conf = 1
	}
	out := Answer{Choice: slug, Confidence: conf, Probabilities: map[string]float64{slug: conf}}
	for _, p := range best.Present {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == slug || !HasSlug(q.Options, p) {
			continue
		}
		out.Probabilities[p] = max(out.Probabilities[p], max(conf, 0.5))
	}
	return out, nil
}
