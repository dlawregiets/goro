package admin

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// TestDeleteKey covers removal and its one limit: a key no request refers to is
// deleted from the page, while a key the history refers to offers only Revoke,
// because deleting it would leave the audit rows pointing at nothing.
func TestDeleteKey(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	session := f.login(t, "admin", "pw")

	token := f.csrfFromGET(t, "/keys", session)
	f.body(t, f.post(t, "/keys", url.Values{"csrf_token": {token}, "name": {"spare"}}, session))
	keys, err := f.db.ListAPIKeys(0)
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys = %v, %v", keys, err)
	}
	spare := keys[0]

	page := f.body(t, f.get(t, "/keys", session))
	if !strings.Contains(page, "/keys/"+itoa(spare.ID)+"/delete") {
		t.Fatalf("unused key has no delete button: %s", page)
	}

	resp := f.post(t, "/keys/"+itoa(spare.ID)+"/delete", url.Values{"csrf_token": {token}}, session)
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete status = %d, want 303", resp.StatusCode)
	}
	if keys, err := f.db.ListAPIKeys(0); err != nil || len(keys) != 0 {
		t.Fatalf("key survived its delete: keys = %v, %v", keys, err)
	}

	// A key with request history can only be revoked.
	token = f.csrfFromGET(t, "/keys", session)
	f.body(t, f.post(t, "/keys", url.Values{"csrf_token": {token}, "name": {"used"}}, session))
	keys, err = f.db.ListAPIKeys(0)
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys = %v, %v", keys, err)
	}
	used := keys[0]
	user, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.InsertRequest(storage.Request{
		TS: time.Now().UTC(), UserID: user.ID, APIKeyID: used.ID, ModelID: 1,
		Alias: "fast", UpstreamModel: "upstream", Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}

	page = f.body(t, f.get(t, "/keys", session))
	if strings.Contains(page, "/keys/"+itoa(used.ID)+"/delete") {
		t.Fatalf("used key still offers delete: %s", page)
	}
	if !strings.Contains(page, "/keys/"+itoa(used.ID)+"/revoke") {
		t.Fatalf("used key no longer offers revoke: %s", page)
	}

	token = f.csrfFromGET(t, "/keys", session)
	resp = f.post(t, "/keys/"+itoa(used.ID)+"/delete", url.Values{"csrf_token": {token}}, session)
	body := f.body(t, resp)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("direct delete of a used key status = %d, want 409: %s", resp.StatusCode, body)
	}
	if keys, err := f.db.ListAPIKeys(0); err != nil || len(keys) != 1 {
		t.Fatalf("used key was deleted: keys = %v, %v", keys, err)
	}
}
