//go:build !integration && test

package webserver

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestReceiptPageRendering verifies the public receipt status page is served
// by the real webserver and embeds the opaque token and the status API call.
func TestReceiptPageRendering(t *testing.T) {
	const token = "receiptpagetoken0123456789abcdefXYZ"

	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Get("http://localhost:53843/receipt?r=" + token)
	if err != nil {
		t.Fatalf("GET /receipt failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for receipt page, got %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	page := string(body)
	for _, required := range []string{
		"Submission receipt",
		token,
		"./api/uploadrequest/receipt",
		"receipt",
	} {
		if !strings.Contains(page, required) {
			t.Errorf("receipt page missing required content %q", required)
		}
	}
}

// TestReceiptPageRequiresToken verifies that opening /receipt without a
// token redirects to the generic error page instead of rendering an empty
// receipt or exposing anything.
func TestReceiptPageRequiresToken(t *testing.T) {
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	for _, url := range []string{
		"http://localhost:53843/receipt",
		"http://localhost:53843/receipt?r=",
	} {
		resp, err := client.Get(url)
		if err != nil {
			t.Fatalf("GET %s failed: %v", url, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusTemporaryRedirect {
			t.Errorf("%s: expected 307 redirect, got %d", url, resp.StatusCode)
			continue
		}
		location := resp.Header.Get("Location")
		if !strings.Contains(location, "error") {
			t.Errorf("%s: expected redirect to error page, got %q", url, location)
		}
	}
}
