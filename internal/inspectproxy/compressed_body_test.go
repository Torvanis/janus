package inspectproxy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"testing"
)

// A compressed body that unpacks past the 32 MB inspection cap is judged on
// its first 32 MB only, and marked complete.
func TestCompressedBodyPastTheCapIsIncomplete(t *testing.T) {
	up := newCountingUpstream(t, jsonReply)
	pol := &fakePolicy{}
	r := policyRig(t, up, pol, false)
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	_, _ = io.WriteString(zw, `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"`)
	pad := bytes.Repeat([]byte("a "), 1<<19)
	for i := 0; i < 33; i++ {
		_, _ = zw.Write(pad)
	}
	_, _ = io.WriteString(zw, fakeKey+`"}]}`)
	_ = zw.Close()
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(z.Bytes()))
	req.Header = clientHeaders(vendorToken)
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	c := pol.seen()
	if len(c) != 1 {
		t.Fatal(len(c))
	}
	if !c[0].Incomplete {
		t.Errorf("a %d byte wire body was cut at %d decoded bytes but reported complete; status %d, upstream hits %d", z.Len(), len(c[0].Body), resp.StatusCode, up.hits.Load())
	}
}
