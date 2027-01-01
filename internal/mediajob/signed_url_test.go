package mediajob

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type deadCaller struct{ base string }

func (c deadCaller) Do(ctx context.Context, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

// An engine can hand out a signed address for a finished video. The error of a
// failed download is logged, so it names the host and not the signature.
func TestDownloadErrorsLeaveOutTheSignature(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	u, _ := url.Parse(dead.URL)
	hosts := []string{u.Hostname()}
	for name, raw := range map[string]string{
		"another host":   dead.URL + "/bucket/video.mp4?X-Amz-Signature=blueberry",
		"the engine":     "/files/video.mp4?sig=blueberry",
		"not an address": "http://a b/video.mp4?sig=blueberry",
	} {
		_, err := CustomEngineFetch(t.Context(), deadCaller{dead.URL}, nil, hosts, raw, 100)
		if err == nil || errors.Is(err, ErrGone) || strings.Contains(err.Error(), "blueberry") {
			t.Errorf("%s: %v", name, err)
		}
		if name == "another host" && !strings.Contains(err.Error(), u.Host) {
			t.Errorf("%s: the host is not named: %v", name, err)
		}
	}
}
