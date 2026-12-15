package customengine

import (
	"fmt"
	"strconv"
	"strings"
)

// JSONPath is a compiled path of the small subset templates use:
//
//	$            the whole document
//	$.a.b        object keys (letters, digits, _ and -)
//	$.a[0]       array index
//	$.a[*].b     every array element (only allowed in result_many)
//	$["a-b"]     quoted key (single or double quotes)
//
// Nothing else (no filters, slices, recursive descent or functions).
type JSONPath struct {
	raw   string
	steps []pathStep
}

type pathStep struct {
	key   string
	index int
	kind  stepKind
}

type stepKind int

const (
	stepKey stepKind = iota
	stepIndex
	stepAll
)

// Compile parses a JSONPath of the supported subset.
func Compile(raw string) (*JSONPath, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "$") {
		return nil, fmt.Errorf("JSONPath %q must start with $", raw)
	}
	p := &JSONPath{raw: s}
	i := 1
	for i < len(s) {
		switch s[i] {
		case '.':
			j := i + 1
			for j < len(s) && isKeyChar(s[j]) {
				j++
			}
			if j == i+1 {
				return nil, fmt.Errorf("JSONPath %q: expected a key after '.' at position %d", raw, i)
			}
			p.steps = append(p.steps, pathStep{kind: stepKey, key: s[i+1 : j]})
			i = j
		case '[':
			end := strings.IndexByte(s[i:], ']')
			if end < 0 {
				return nil, fmt.Errorf("JSONPath %q: unclosed '['", raw)
			}
			inner := s[i+1 : i+end]
			switch {
			case inner == "*":
				p.steps = append(p.steps, pathStep{kind: stepAll})
			case len(inner) >= 2 && (inner[0] == '"' || inner[0] == '\'') && inner[len(inner)-1] == inner[0]:
				key := inner[1 : len(inner)-1]
				if key == "" || strings.ContainsAny(key, `"'`) {
					return nil, fmt.Errorf("JSONPath %q: bad quoted key %s", raw, inner)
				}
				p.steps = append(p.steps, pathStep{kind: stepKey, key: key})
			default:
				n, err := strconv.Atoi(inner)
				if err != nil || n < 0 || inner[0] == '+' {
					return nil, fmt.Errorf("JSONPath %q: [%s] is not an index, [*] or a quoted key", raw, inner)
				}
				p.steps = append(p.steps, pathStep{kind: stepIndex, index: n})
			}
			i += end + 1
		default:
			return nil, fmt.Errorf("JSONPath %q: unexpected %q at position %d (only .key, [n], [*] and [\"key\"] are supported)", raw, s[i], i)
		}
	}
	return p, nil
}

func isKeyChar(c byte) bool {
	return c == '_' || c == '-' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// HasWildcard reports whether the path uses [*].
func (p *JSONPath) HasWildcard() bool {
	for _, st := range p.steps {
		if st.kind == stepAll {
			return true
		}
	}
	return false
}

// Get returns every value the path selects in a decoded JSON document
// (map[string]any / []any trees). A path without [*] returns at most one
// value; a missing key or index returns none.
func (p *JSONPath) Get(doc any) []any {
	cur := []any{doc}
	for _, st := range p.steps {
		var next []any
		for _, v := range cur {
			switch st.kind {
			case stepKey:
				if m, ok := v.(map[string]any); ok {
					if x, ok := m[st.key]; ok {
						next = append(next, x)
					}
				}
			case stepIndex:
				if a, ok := v.([]any); ok && st.index < len(a) {
					next = append(next, a[st.index])
				}
			case stepAll:
				if a, ok := v.([]any); ok {
					next = append(next, a...)
				}
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil
		}
	}
	return cur
}

// GetOne returns the first selected value.
func (p *JSONPath) GetOne(doc any) (any, bool) {
	vals := p.Get(doc)
	if len(vals) == 0 {
		return nil, false
	}
	return vals[0], true
}
