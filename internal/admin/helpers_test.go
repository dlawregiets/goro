package admin

import (
	"regexp"
	"strconv"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

var (
	csrfPattern = regexp.MustCompile(`name="csrf_token" value="([0-9a-f]+)"`)
	keyPattern  = regexp.MustCompile(`goro-[A-Za-z0-9_-]+`)
)

// extractCSRF pulls the first CSRF token out of a rendered page.
func extractCSRF(body string) (string, bool) {
	m := csrfPattern.FindStringSubmatch(body)
	if len(m) != 2 {
		return "", false
	}
	return m[1], true
}

// extractKey pulls the first plaintext API key out of a rendered page.
func extractKey(body string) string {
	return keyPattern.FindString(body)
}

// bcryptHash hashes a password the way the admin UI does.
func bcryptHash(password string) (string, error) {
	// A low cost keeps tests fast; the UI uses bcrypt.DefaultCost.
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	return string(hash), err
}

// itoa formats an id for URL building.
func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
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

func TestExtractKey(t *testing.T) {
	if got := extractKey(`<code class="key">goro-abc123</code>`); got != "goro-abc123" {
		t.Fatalf("extractKey = %q", got)
	}
	if got := extractKey("nothing here"); got != "" {
		t.Fatalf("extractKey = %q, want empty", got)
	}
}
