package adapter

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The signatures and wire paths come from botocore 1.44.23 (SigV4Auth and the
// bedrock-runtime client) for the same request, keys and clock. AWS encodes
// the path once more in the string it signs, so "%3A" is signed as "%253A".
func TestBedrockSignatureMatchesBotocore(t *testing.T) {
	now := time.Date(2026, 12, 29, 1, 2, 3, 0, time.UTC)
	for path, want := range map[string]string{
		"/model/plain/converse": "119bc81c24b7bcf63029a723e94ecab0146bd06c91564c1c9824ec95f3f5efaa",
		"/model/anthropic.claude-haiku-4-5-20251001-v1:0/converse":                                                                 "9bf0dda23980e93d9734668926f8943baeadd371bf1334967284aee46f76671e",
		"/model/anthropic.claude-haiku-4-5-20251001-v1%3A0/converse":                                                               "fb8a808fb6b4ad8b530e21cd90dfb8d0a9f57980b729f5f4710530e712ea9fb7",
		"/model/arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Ainference-profile%2Fus.anthropic.claude-x-v1%3A0/converse-stream": "a56cfeec9e5a3d5fcffc13f801aea92624460e96583626e0e50e2f5bb8f19f88",
	} {
		req, err := http.NewRequest(http.MethodPost, "https://bedrock-runtime.us-east-1.amazonaws.com"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if err := signAWSV4(req, []byte("{}"), awsCredentials{AccessKeyID: "AKID", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}, "us-east-1", "bedrock", now); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+want) {
			t.Errorf("%s\n got %s\nwant Signature=%s", path, got, want)
		}
	}
}

// The model id goes on the wire the way AWS's own client writes it, and the
// caller's query string is not added to a URL that is already signed.
func TestBedrockURLIsWhatWasSigned(t *testing.T) {
	for model, want := range map[string]string{
		"anthropic.claude-haiku-4-5-20251001-v1:0":                                            "anthropic.claude-haiku-4-5-20251001-v1%3A0",
		"arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-x-v1:0": "arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Ainference-profile%2Fus.anthropic.claude-x-v1%3A0",
	} {
		p, err := (&Bedrock{}).Prepare(Upstream{BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com", APIKey: "AKID:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
			&Request{Method: http.MethodPost, Path: "/v1/chat/completions", Header: http.Header{}, Model: model, Body: []byte(`{"messages":[{"role":"user","content":"x"}]}`)})
		if err != nil {
			t.Fatal(err)
		}
		p.AddQuery("beta=true")
		want = "https://bedrock-runtime.us-east-1.amazonaws.com/model/" + want + "/converse"
		sent, err := http.NewRequest(http.MethodPost, p.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := sent.URL.String(); got != want {
			t.Errorf("sent to %s\n   want %s", got, want)
		}
	}
	open := Prepared{URL: "https://x/v1beta/models/m:streamGenerateContent?alt=sse"}
	open.AddQuery("beta=true")
	if open.URL != "https://x/v1beta/models/m:streamGenerateContent?alt=sse&beta=true" {
		t.Errorf("query added as %s", open.URL)
	}
}
