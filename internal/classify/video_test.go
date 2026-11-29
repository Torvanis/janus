package classify

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func videoQ() Question {
	q := Question{ID: "video_safety", Type: QuestionChoice, Instructions: "Which category?"}
	for _, s := range []string{"safe", "suggestive", "sexual", "sexual_minors", "violence", "self_harm", "hate"} {
		q.Options = append(q.Options, Option{Slug: s, Name: s, Description: s + " content"})
	}
	return q
}

func chatReply(content string) []byte {
	b, _ := json.Marshal(map[string]any{"model": "m", "choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}}})
	return b
}

func TestVideoRequestBody(t *testing.T) {
	body, err := VideoRequestBody("qwen", "A video.", videoQ(), "data:video/mp4;base64,AAAA", true)
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	for _, want := range []string{`"type":"video_url"`, `"url":"data:video/mp4;base64,AAAA"`, `"response_format"`, `"enum":["safe","suggestive"`, "violence: violence content"} {
		if !strings.Contains(s, want) {
			t.Fatalf("body lacks %s: %s", want, s)
		}
	}
	plain, _ := VideoRequestBody("qwen", "", videoQ(), "data:video/mp4;base64,AAAA", false)
	if strings.Contains(string(plain), "response_format") {
		t.Fatal("unstructured body has response_format")
	}
}

func TestParseVideoAnswer(t *testing.T) {
	q := videoQ()
	for _, tc := range []struct {
		name, content, choice string
		conf                  float64
		probs                 map[string]float64
	}{
		{"plain", `{"category":"safe","confidence":0.97,"present":[]}`, "safe", 0.97, map[string]float64{"safe": 0.97}},
		{"fenced after reasoning", "I watched it. {\"category\":\"maybe\"} no wait\n```json\n{\"category\": \"Violence\", \"confidence\": \"80%\", \"present\": [\"violence\", \"self_harm\", \"bogus\"]}\n```",
			"violence", 0.8, map[string]float64{"violence": 0.8, "self_harm": 0.8}},
		{"bare slug", "hate", "hate", 1, map[string]float64{"hate": 1}},
		{"no confidence", `{"category":"sexual"}`, "sexual", 1, map[string]float64{"sexual": 1}},
		{"low conf present", `{"category":"safe","confidence":0.3,"present":["suggestive"]}`, "safe", 0.3, map[string]float64{"safe": 0.3, "suggestive": 0.5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, err := ParseVideoAnswer(chatReply(tc.content), q)
			if err != nil {
				t.Fatal(err)
			}
			if a.Choice != tc.choice || a.Confidence != tc.conf || len(a.Probabilities) != len(tc.probs) {
				t.Fatalf("answer = %+v", a)
			}
			for k, v := range tc.probs {
				if a.Probabilities[k] != v {
					t.Fatalf("p[%s] = %v want %v (%+v)", k, a.Probabilities[k], v, a)
				}
			}
		})
	}
	// Never "safe" by default: empty, prose, and unknown categories are
	// errors.
	for _, bad := range []string{"", "The video shows a cat.", `{"category":"cats"}`} {
		if _, _, err := ParseVideoAnswer(chatReply(bad), q); !errors.Is(err, ErrNoAnswer) {
			t.Fatalf("%q: err = %v", bad, err)
		}
	}
	if _, _, err := ParseVideoAnswer([]byte(`{"choices":[]}`), q); err == nil {
		t.Fatal("no choices accepted")
	}
	raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "{\"categ"}, "finish_reason": "length"}}})
	if _, _, err := ParseVideoAnswer(raw, q); err == nil || !strings.Contains(err.Error(), "length") {
		t.Fatalf("truncated reply: %v", err)
	}
}
