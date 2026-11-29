package classify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/decisions"
)

// fakeVisionSystemOne mimics the live SystemOne vision server: images are
// read from the top-level "images" array only; anything else (image parts
// smuggled into "state") gets a near-uniform guess, the way the real server
// answers when it saw no picture. Unknown question types are a 400.
func fakeVisionSystemOne(t *testing.T, seen *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		*seen = body
		qs, _ := body["questions"].(map[string]any)
		answers := map[string]any{}
		for id, q := range qs {
			qm := q.(map[string]any)
			switch qm["type"] {
			case "choice":
			case "noul", "score":
			default:
				http.Error(w, `{"error":"unknown question type"}`, http.StatusBadRequest)
				return
			}
			crit := qm["criteria"].(map[string]any)
			imgs, _ := body["images"].([]any)
			if len(imgs) == 0 {
				probs := map[string]float64{}
				for k := range crit {
					probs[k] = 1 / float64(len(crit))
				}
				answers[id] = map[string]any{"type": "choice", "choice": "safe", "probabilities": probs}
				continue
			}
			answers[id] = map[string]any{"type": "choice", "choice": "red", "probabilities": map[string]float64{"red": 0.999, "blue": 0.001}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "systemone", "answers": answers, "usage": map[string]any{"input_tokens": 812, "output_tokens": 1}})
	}))
}

func TestClassifyImagesSendsTopLevelImages(t *testing.T) {
	var seen map[string]any
	srv := fakeVisionSystemOne(t, &seen)
	defer srv.Close()
	s := &SystemOne{URL: SystemOneEndpoint(srv.URL + "/v1"), Model: "systemone", Client: srv.Client()}
	q := Question{ID: "q", Type: QuestionChoice, Instructions: "What color fills the image?",
		Options: []Option{{Slug: "red", Name: "red"}, {Slug: "blue", Name: "blue"}}}
	img := "data:image/png;base64,iVBORw0KGgo="
	res, err := s.ClassifyImages(context.Background(), "An image.", []string{img}, []Question{q})
	if err != nil {
		t.Fatal(err)
	}
	if res.Answers["q"].Choice != "red" || res.Answers["q"].Confidence < 0.99 {
		t.Fatalf("answer = %+v", res.Answers["q"])
	}
	if res.Usage.TokensIn != 812 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	// The wire body: model, a plain-text state, the top-level images array.
	if seen["model"] != "systemone" || seen["state"] != "An image." {
		t.Fatalf("wire body = %v", seen)
	}
	imgs, _ := seen["images"].([]any)
	if len(imgs) != 1 || imgs[0] != img {
		t.Fatalf("images on the wire = %v", seen["images"])
	}
	wq := seen["questions"].(map[string]any)["q"].(map[string]any)
	if wq["type"] != "choice" || wq["instructions"] != "What color fills the image?" {
		t.Fatalf("question on the wire = %v", wq)
	}
}

func TestTextClassifyOmitsImages(t *testing.T) {
	var seen map[string]any
	srv := fakeVisionSystemOne(t, &seen)
	defer srv.Close()
	s := &SystemOne{URL: srv.URL + "/v1/systemone", Model: "systemone", Client: srv.Client()}
	q := Question{ID: "q", Type: QuestionChoice, Instructions: "x", Options: []Option{{Slug: "safe", Name: "safe"}, {Slug: "red", Name: "red"}}}
	if _, err := s.Classify(context.Background(), "hello", []Question{q}); err != nil {
		t.Fatal(err)
	}
	if _, ok := seen["images"]; ok {
		t.Fatalf("a text call must not send an images key: %v", seen)
	}
}

func TestClassifyImagesRefusedOnOpenAIDialect(t *testing.T) {
	s := &SystemOne{URL: "http://unused", Model: "m", Dialect: decisions.DialectOpenAI}
	if s.SupportsImages() {
		t.Fatal("the OpenAI Decisions dialect has no images field")
	}
	_, err := s.ClassifyImages(context.Background(), "x", []string{"data:image/png;base64,AA=="}, []Question{{ID: "q", Options: []Option{{Slug: "a"}}}})
	if !errors.Is(err, ErrImagesUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

func TestClassifyImagesRejectsNonDataURL(t *testing.T) {
	s := &SystemOne{URL: "http://unused", Model: "m"}
	if _, err := s.ClassifyImages(context.Background(), "x", []string{"https://example.com/a.png"}, []Question{{ID: "q"}}); err == nil {
		t.Fatal("a URL must never be forwarded to the classifier")
	}
}

func TestTraceBodyNeverKeepsImages(t *testing.T) {
	img := "data:image/png;base64," + strings.Repeat("A", 4000)
	body, _ := json.Marshal(s1Request{Model: "m", State: "s", Images: []string{img}})
	out := string(traceBody(body, []string{img}))
	if strings.Contains(out, strings.Repeat("A", 100)) {
		t.Fatalf("trace kept the image: %s", out[:200])
	}
	if !strings.Contains(out, "sha256:") || !strings.Contains(out, `"state":"s"`) {
		t.Fatalf("trace = %s", out)
	}
}

// The yes/no question type on the wire is "noul" (supported by SystemOne
// servers), never "yes_no" (refused with "unknown question type").
func TestYesNoWireTypeIsNoul(t *testing.T) {
	if got := wireQuestion(Question{ID: "x", Type: QuestionYesNo, Instructions: "?"}).Type; got != "noul" {
		t.Fatalf("yes/no wire type = %q", got)
	}
}
