package admin

import (
	"regexp"
	"testing"
)

var csrfPattern = regexp.MustCompile(`name="csrf_token" value="([0-9a-f]+)"`)

// extractCSRF pulls the first CSRF token out of a rendered page.
func extractCSRF(body string) (string, bool) {
	m := csrfPattern.FindStringSubmatch(body)
	if len(m) != 2 {
		return "", false
	}
	return m[1], true
}

func TestExtractCSRF(t *testing.T) {
	token, ok := extractCSRF(`<input type="hidden" name="csrf_token" value="deadbeef">`)
	if !ok || token != "deadbeef" {
		t.Fatalf("extractCSRF = %q, %v", token, ok)
	}
	if _, ok := extractCSRF(`<input name="other" value="x">`); ok {
		t.Fatal("extractCSRF found a token where there is none")
	}
}
