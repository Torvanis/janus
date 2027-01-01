package safehttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestWithoutURLKeepsTheReasonOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/x?sig=blueberry", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("the request should fail")
	}
	_, parse := http.NewRequest(http.MethodGet, "http://a b/?sig=blueberry", nil)
	for _, in := range []error{err, fmt.Errorf("fetch: %w", err), parse} {
		if !strings.Contains(in.Error(), "blueberry") {
			t.Fatalf("control: %v", in)
		}
		if got := WithoutURL(in); got == nil || strings.Contains(got.Error(), "blueberry") {
			t.Errorf("%v became %v", in, got)
		}
	}
	if got := WithoutURL(err); !errors.Is(got, context.Canceled) {
		t.Errorf("the reason is lost: %v", got)
	}
	plain := errors.New("plain")
	if WithoutURL(plain) != plain || WithoutURL(nil) != nil {
		t.Error("an error without an address was changed")
	}
}
