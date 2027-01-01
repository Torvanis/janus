package stream

import "bytes"

// splitSSE returns the JSON payload of a "data: {...}" line with its
// surrounding bytes, or ok=false for non-data lines and [DONE].
func splitSSE(raw []byte) (payload, prefix, suffix []byte, ok bool) {
	e := readEvent(raw)
	if e.doc == nil {
		return nil, nil, nil, false
	}
	return bytes.TrimSuffix(bytes.TrimPrefix(raw, e.prefix), e.suffix), e.prefix, e.suffix, true
}
