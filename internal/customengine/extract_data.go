package customengine

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// Reading the answers of the operations that do not make media: a
// transcript (text), embeddings (vectors) and rerank scores.

// ExtractText reads a text result: the string at r.Path, or the whole
// answer when the path is empty (an engine answering text/plain; a JSON
// string answer is unquoted).
func ExtractText(body []byte, contentType string, r Result) (string, error) {
	if r.Path == "" {
		if strings.Contains(mediaType(contentType), "json") {
			var s string
			if json.Unmarshal(body, &s) == nil {
				return s, nil
			}
			return "", fmt.Errorf("the engine answered JSON; set the result path to the text (for example $.text)")
		}
		if !utf8.Valid(body) {
			return "", fmt.Errorf("the engine's answer is not text")
		}
		return strings.TrimSpace(string(body)), nil
	}
	doc, err := DecodeJSON(body)
	if err != nil {
		return "", err
	}
	p, err := Compile(r.Path)
	if err != nil {
		return "", err
	}
	v, ok := p.GetOne(doc)
	if !ok {
		return "", fmt.Errorf("the engine's answer has no result at %s", r.Path)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("the result at %s is not text", r.Path)
	}
	return s, nil
}

// ExtractVectors reads an embeddings result: r.Path selects an array of
// vectors, one vector, or (with [*]) each vector. want is the number of
// inputs; the answer must hold exactly that many vectors of numbers, all
// the same length.
func ExtractVectors(body []byte, r Result, want int) ([][]float64, error) {
	doc, err := DecodeJSON(body)
	if err != nil {
		return nil, err
	}
	p, err := Compile(r.Path)
	if err != nil {
		return nil, err
	}
	matches := p.Get(doc)
	var raw []any
	if p.HasWildcard() {
		raw = matches
	} else if len(matches) > 0 {
		arr, ok := matches[0].([]any)
		if !ok {
			return nil, fmt.Errorf("the result at %s is not a list of numbers", r.Path)
		}
		if len(arr) > 0 {
			if _, nested := arr[0].([]any); nested {
				raw = arr
			} else {
				raw = []any{arr}
			}
		}
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("the engine's answer has no vectors at %s", r.Path)
	}
	if len(raw) != want {
		return nil, fmt.Errorf("the engine returned %d vectors for %d inputs", len(raw), want)
	}
	out := make([][]float64, len(raw))
	for i, x := range raw {
		arr, ok := x.([]any)
		if !ok || len(arr) == 0 {
			return nil, fmt.Errorf("vector %d at %s is not a list of numbers", i, r.Path)
		}
		vec := make([]float64, len(arr))
		for j, n := range arr {
			f, ok := finiteNumber(n)
			if !ok {
				return nil, fmt.Errorf("vector %d at %s holds %v, which is not a number", i, r.Path, stringify(n))
			}
			vec[j] = f
		}
		if i > 0 && len(vec) != len(out[0]) {
			return nil, fmt.Errorf("the vectors at %s differ in length (%d and %d)", r.Path, len(out[0]), len(vec))
		}
		out[i] = vec
	}
	return out, nil
}

// Scored is one document's rerank score.
type Scored struct {
	Index int     `json:"index"`
	Score float64 `json:"score"`
}

// ExtractScores reads a rerank result for n documents. r.Path selects an
// array of numbers aligned with the documents, or an array of objects
// whose r.Index (default: the position) and r.Score (default $.score,
// then $.relevance_score) paths give each document's index and score. An
// engine that applied top_n may return fewer objects than documents.
func ExtractScores(body []byte, r Result, n int) ([]Scored, error) {
	doc, err := DecodeJSON(body)
	if err != nil {
		return nil, err
	}
	p, err := Compile(r.Path)
	if err != nil {
		return nil, err
	}
	items := p.Get(doc)
	if !p.HasWildcard() {
		items = nil
		if v, ok := p.GetOne(doc); ok {
			arr, isArr := v.([]any)
			if !isArr {
				return nil, fmt.Errorf("the result at %s is not a list", r.Path)
			}
			items = arr
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("the engine's answer has no scores at %s", r.Path)
	}
	var indexPath, scorePath *JSONPath
	if r.Index != "" {
		if indexPath, err = Compile(r.Index); err != nil {
			return nil, err
		}
	}
	scorePaths := []string{"$.score", "$.relevance_score"}
	if r.Score != "" {
		scorePaths = []string{r.Score}
	}
	out := make([]Scored, 0, len(items))
	seen := map[int]bool{}
	aligned := false
	for i, it := range items {
		s := Scored{Index: i}
		if f, ok := finiteNumber(it); ok {
			aligned = true
			s.Score = f
		} else if obj, ok := it.(map[string]any); ok {
			found := false
			for _, sp := range scorePaths {
				if scorePath, err = Compile(sp); err != nil {
					return nil, err
				}
				if v, ok := scorePath.GetOne(obj); ok {
					if s.Score, found = finiteNumber(v); !found {
						return nil, fmt.Errorf("score %d (%s) is not a number", i, sp)
					}
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("score %d has no number at %s", i, strings.Join(scorePaths, " or "))
			}
			if indexPath != nil {
				v, ok := indexPath.GetOne(obj)
				f, isNum := finiteNumber(v)
				if !ok || !isNum || f != math.Trunc(f) {
					return nil, fmt.Errorf("score %d has no whole number at %s", i, r.Index)
				}
				s.Index = int(f)
			}
		} else {
			return nil, fmt.Errorf("score %d at %s is neither a number nor an object", i, r.Path)
		}
		if s.Index < 0 || s.Index >= n {
			return nil, fmt.Errorf("score %d names document %d; there are %d", i, s.Index, n)
		}
		if seen[s.Index] {
			return nil, fmt.Errorf("document %d is scored twice", s.Index)
		}
		seen[s.Index] = true
		out = append(out, s)
	}
	if aligned && len(out) != n {
		return nil, fmt.Errorf("the engine returned %d scores for %d documents", len(out), n)
	}
	return out, nil
}

func finiteNumber(x any) (float64, bool) {
	switch v := x.(type) {
	case json.Number:
		f, err := v.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case int:
		return float64(v), true
	}
	return 0, false
}
