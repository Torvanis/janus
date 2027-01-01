package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
)

// errReferenceInTail stops an upload whose unbuffered remainder refers to a
// stored object: whose it is could not be checked before the request was
// sent. The provider never receives the complete body.
var errReferenceInTail = errors.New("the unbuffered part of the request body refers to a stored object")

// referenceScan walks a JSON document byte by byte and collects the stored
// object ids it refers to. It reads what the provider's parser reads: escaped
// characters are decoded and a repeated field counts every time. It holds one
// key and one value at most, so it can keep running over a body of any size
// as it streams past.
type referenceScan struct {
	ids []string

	open   []refLevel // the containers around the current position
	deeper int        // containers past maxReferenceDepth, which are not followed

	inStr, esc, escaped bool
	isKey, keep, over   bool
	buf                 []byte
}

type refLevel struct {
	object bool
	// ref: the container is itself the value of a reference field.
	ref bool
	// atKey: the next string of an object is a field name.
	atKey bool
	// valueRef: the field just named refers to a stored object.
	valueRef bool
}

const (
	maxReferenceDepth = 64
	// maxReferenceKeyBytes bounds a field name held in memory. A longer one
	// is taken for a reference field: only its value then decides.
	maxReferenceKeyBytes = 1 << 10
)

// guard watches the unbuffered remainder of the body.
func (s *referenceScan) guard(rest io.Reader) io.Reader {
	if s == nil {
		return rest
	}
	s.ids = nil // those of the buffered part were checked
	return &referenceGuard{r: rest, scan: s}
}

type referenceGuard struct {
	r    io.Reader
	scan *referenceScan
}

func (g *referenceGuard) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	g.scan.feed(p[:n])
	if len(g.scan.ids) > 0 {
		return 0, errReferenceInTail
	}
	return n, err
}

func (s *referenceScan) feed(p []byte) {
	for i := 0; i < len(p); i++ {
		c := p[i]
		if s.inStr {
			if !s.keep && !s.esc && c != '"' && c != '\\' {
				// Skip ahead through text nobody asked about.
				next := bytes.IndexAny(p[i:], "\"\\")
				if next < 0 {
					return
				}
				i += next
				c = p[i]
			}
			s.inString(c)
			continue
		}
		switch c {
		case '"':
			s.beginString()
		case '{', '[':
			if len(s.open) >= maxReferenceDepth {
				s.deeper++
				continue
			}
			s.open = append(s.open, refLevel{object: c == '{', atKey: c == '{', ref: s.valueIsReference()})
		case '}', ']':
			if s.deeper > 0 {
				s.deeper--
			} else if len(s.open) > 0 {
				s.open = s.open[:len(s.open)-1]
			}
		case ',':
			if top := s.top(); top != nil {
				top.atKey = top.object
			}
		}
	}
}

func (s *referenceScan) top() *refLevel {
	if len(s.open) == 0 || s.deeper > 0 {
		return nil
	}
	return &s.open[len(s.open)-1]
}

// valueIsReference reports whether a value at this position is one a
// reference field holds.
func (s *referenceScan) valueIsReference() bool {
	top := s.top()
	switch {
	case top == nil:
		return false
	case top.object:
		return top.valueRef
	}
	return top.ref
}

func (s *referenceScan) beginString() {
	top := s.top()
	s.inStr, s.esc, s.escaped, s.over, s.buf = true, false, false, false, s.buf[:0]
	s.isKey = top != nil && top.object && top.atKey
	s.keep = s.isKey || s.valueIsReference()
}

func (s *referenceScan) inString(c byte) {
	if c == '"' && !s.esc {
		s.inStr = false
		if s.keep {
			s.endString()
		}
		return
	}
	s.esc = c == '\\' && !s.esc
	s.escaped = s.escaped || s.esc
	if !s.keep || s.over {
		return
	}
	limit := maxObjectIDBytes * 6 // every character may be a \uXXXX escape
	if s.isKey {
		limit = maxReferenceKeyBytes
	}
	if len(s.buf) >= limit {
		s.over = true
		return
	}
	s.buf = append(s.buf, c)
}

func (s *referenceScan) endString() {
	text := string(s.buf)
	if s.escaped && !s.over && json.Unmarshal([]byte(`"`+text+`"`), &text) != nil {
		text = ""
	}
	if s.isKey {
		top := s.top()
		top.atKey = false
		// {"conversation": {"id": "conv_…"}}: the id of an object that is
		// itself the value of a reference field.
		top.valueRef = s.over || isReferenceKey(text) || (top.ref && text == "id")
		return
	}
	if !s.over && len(text) <= maxObjectIDBytes && trackedIDPattern.MatchString(text) && !slices.Contains(s.ids, text) {
		s.ids = append(s.ids, text)
	}
}
