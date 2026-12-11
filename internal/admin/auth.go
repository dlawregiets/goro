package admin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/dlawregiets/goro/internal/storage"
)

// dummyPasswordHash is a bcrypt hash of a throwaway password, compared when no
// user matches so an unknown username costs the same as a known one.
const dummyPasswordHash = "$2a$10$i1IG5bFhv3g6RCI0ngu67OezkbOgQ/ynlB5xfYb/nhUNkG2/OmKSS"

// loginFailWindow is how long a failed attempt counts against an IP.
const loginFailWindow = 15 * time.Minute

// loginGuard stalls repeated password guessing per client IP and account:
// each recent failure adds a second to the next failed attempt, capped at 8.
// The key combines IP and username, so behind a reverse proxy — where every
// browser shares one address — an attacker only throttles the account they
// are guessing at, and a success clears only that account's slate. Attempts
// still in flight count toward that delay, so a parallel burst's *responses*
// finish spread out over seconds instead of together.
//
// The delay alone would not bound parallel guessing — every goroutine in a
// burst could run its bcrypt comparison at once and merely have its response
// held — so login also holds comparison permits (see acquireCompare): at
// most loginComparePermits bcrypt comparisons per account, and
// loginGlobalComparePermits server-wide, run at any moment, which is what
// actually caps guesses per second. Permits are released as
// soon as the comparison finishes, before any failure delay is slept.
type loginGuard struct {
	mu        sync.Mutex
	fails     map[string]loginFails
	comparing map[string]int
}

// loginComparePermits bounds concurrent password comparisons per account,
// and loginGlobalComparePermits bounds them server-wide: per-account permits
// alone would let a spray of distinct usernames run unbounded concurrent
// bcrypt work (each against the dummy hash for unknown names).
const (
	loginComparePermits       = 2
	loginGlobalComparePermits = 8
)

// loginCompareWait bounds how long login queues for a comparison permit
// before answering 429.
const loginCompareWait = 5 * time.Second

// acquireCompare waits (polling) for one of key's limit comparison permits,
// reporting false when none frees up within timeout.
func (g *loginGuard) acquireCompare(key string, limit int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		g.mu.Lock()
		if g.comparing == nil {
			g.comparing = make(map[string]int)
		}
		if g.comparing[key] < limit {
			g.comparing[key]++
			g.mu.Unlock()
			return true
		}
		g.mu.Unlock()
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// releaseCompare returns a permit taken by acquireCompare.
func (g *loginGuard) releaseCompare(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.comparing[key] <= 1 {
		delete(g.comparing, key)
		return
	}
	g.comparing[key]--
}

type loginFails struct {
	n        int
	inflight int
	last     time.Time
}

// loginGuardMaxKeys bounds the in-memory map: an attacker spraying unique
// usernames must not grow it without limit. The bound is enforced lazily —
// only when the map is full does enter sweep expired entries and evict the
// least-recently-failed idle ones, trimming to 90% of the cap so the sort
// stays rare instead of running on every attempt once an attacker fills the
// map (each enter would otherwise add one, sort all ~4097 keys under the
// mutex, and evict one, forever). The per-account database counter still
// applies to real accounts regardless of eviction here.
const loginGuardMaxKeys = 4096

// enter registers an attempt and returns how long it must wait first.
func (g *loginGuard) enter(key string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fails == nil {
		g.fails = make(map[string]loginFails)
	}
	now := time.Now()
	// Expiry sweep: every attempt while the map is small (cheap, and keeps
	// the window semantics exact in normal use); under a spray that fills
	// the map, only when the cap trips — stale entries are bounded by the
	// cap either way, and expiry under flood is lazy.
	sweepExpired := func() {
		for k, f := range g.fails {
			if now.Sub(f.last) > loginFailWindow && f.inflight == 0 {
				delete(g.fails, k)
			}
		}
	}
	if len(g.fails) > loginGuardMaxKeys {
		sweepExpired()
		if len(g.fails) > loginGuardMaxKeys {
			keys := slices.SortedFunc(maps.Keys(g.fails), func(a, b string) int {
				return g.fails[a].last.Compare(g.fails[b].last)
			})
			for _, k := range keys {
				if len(g.fails) <= loginGuardMaxKeys*9/10 {
					break
				}
				if g.fails[k].inflight == 0 {
					delete(g.fails, k)
				}
			}
		}
	} else if len(g.fails) <= 1024 {
		sweepExpired()
	}
	f := g.fails[key]
	f.inflight++
	g.fails[key] = f
	return time.Duration(min(f.n+f.inflight-1, 8)) * time.Second
}

// accountLoginDelay is the persistent per-account backoff schedule: failure
// number 6 waits 1s, doubling to an 8s cap. It counts in the database, so it
// applies from every source IP and survives restarts — the in-memory per-IP
// guard alone did neither. The count decays in RecordLoginFailure when the
// previous failure is over 15 minutes old, and a success clears it.
//
// The delay is slept only after a failed attempt (see login): throttling
// must slow guessing, never the legitimate user's correct password, which
// an attacker could otherwise park behind a permanent 30s wait. The 8s cap
// also keeps failure responses inside typical browser/proxy timeouts.
func (a *Admin) accountLoginDelay(username string) time.Duration {
	n, _, err := a.db.LoginFailures(username)
	if err != nil {
		// Fail closed-ish: a database hiccup must not silently drop the
		// throttle, so fall back to the cap while it lasts.
		log.Printf("goro: read login failures: %v", err)
		return 8 * time.Second
	}
	if n <= 5 {
		return 0
	}
	// Cap before shifting: 1<<(n-6) * time.Second overflows int64 once
	// n-6 >= 34 (the product wraps negative and min would keep it, making
	// the delay vanish exactly when failures pile up).
	if n >= 9 {
		return 8 * time.Second
	}
	return time.Duration(1<<(n-6)) * time.Second
}

// leave settles an attempt: a success clears the slate, a failure counts.
func (g *loginGuard) leave(key string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, present := g.fails[key]
	if !present {
		return
	}
	f.inflight--
	if ok {
		delete(g.fails, key)
		return
	}
	f.n++
	f.last = time.Now()
	g.fails[key] = f
}

// userKey is the context key holding the authenticated user.
type userKey struct{}

// contextWithUser stashes the authenticated user on the request context.
func contextWithUser(r *http.Request, u storage.User) context.Context {
	return context.WithValue(r.Context(), userKey{}, u)
}

// userFrom returns the authenticated user.
func userFrom(r *http.Request) (storage.User, bool) {
	u, ok := r.Context().Value(userKey{}).(storage.User)
	return u, ok
}

// ResetUserPassword sets one user's password once, for recovery from a lost
// password, and re-arms the forced change. A disabled account is enabled again:
// the new password is useless to an account that cannot sign in. Unlike
// BootstrapAdmin it is never called automatically.
func (a *Admin) ResetUserPassword(username, password string) error {
	if msg := passwordProblem(password); msg != "" {
		return errors.New(msg)
	}
	user, err := a.db.UserByUsername(username)
	if errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("no such user: %q", username)
	}
	if err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	// One transaction: the new hash, the re-armed forced change, the enabled
	// flag and the sign-out of every open session apply together.
	if err := a.db.RecoverPassword(user.ID, string(hash)); err != nil {
		return err
	}
	enabled := ""
	if user.Disabled {
		enabled = " (account enabled)"
	}
	log.Printf("goro: reset the password for %s%s; a new password must be chosen at next sign-in", user.Username, enabled)
	return nil
}

// findAdmin returns the first admin account.
func findAdmin(users []storage.User) (storage.User, bool) {
	for _, u := range users {
		if u.Role == "admin" {
			return u, true
		}
	}
	return storage.User{}, false
}

// BootstrapAdmin creates the first admin on a fresh database, using the
// configured password or a generated one printed to stdout. The new admin must
// change that password before using anything else. On later starts it does
// nothing: GORO_ADMIN_PASSWORD is a first-start value, never a live reset.
func (a *Admin) BootstrapAdmin(password string) error {
	users, err := a.db.ListUsers()
	if err != nil {
		return err
	}
	if len(users) > 0 {
		if _, found := findAdmin(users); !found {
			log.Printf("goro: no admin account exists; refusing to create one on a non-empty database")
		}
		return nil
	}

	generated := false
	if password == "" {
		buf := make([]byte, 12)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		password = base64.RawURLEncoding.EncodeToString(buf)
		generated = true
	}

	// The starter password is forced to change at first sign-in, but it is
	// still a real credential until then (and the env value often lingers in
	// a .env file), so it meets the same policy as every user-chosen one.
	// Checked here, only on the create-first-admin path: existing installs
	// that still export GORO_ADMIN_PASSWORD are unaffected (the len(users)
	// return above), and loadConfig stays permissive for the same reason.
	if msg := passwordProblem(password); msg != "" {
		return errors.New(msg)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	admin, err := a.db.CreateUser("admin", string(hash), "admin")
	if err != nil {
		return err
	}
	if err := a.db.SetMustChangePassword(admin.ID, true); err != nil {
		return err
	}
	if !generated {
		log.Printf("goro: first start: created admin with the password from GORO_ADMIN_PASSWORD; a new password must be chosen at first sign-in")
	}
	if generated {
		log.Printf("goro: first-start admin password: %s (change it after signing in)", password)
	}
	return nil
}

// loginPage renders the login form, explaining the first-start state when the
// admin still has to choose a password.
func (a *Admin) loginPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, http.StatusOK, "login.html", viewData{FirstRun: a.firstRunPending()})
}

// firstRunPending reports whether the only admin still needs to change the
// starter password.
func (a *Admin) firstRunPending() bool {
	users, err := a.db.ListUsers()
	if err != nil {
		return false
	}
	admin, found := findAdmin(users)
	return found && admin.MustChangePassword
}

// login authenticates a username and password.
func (a *Admin) login(w http.ResponseWriter, r *http.Request) {
	// Login has no session yet, so a CSRF token cannot protect it: a cross-site
	// form would submit the attacker's own credentials through the victim's
	// browser and land the victim in the attacker's account. Browsers always
	// send Origin on cross-site posts; refuse the mismatch.
	if a.crossSiteLogin(r) {
		// Logs the pair so a proxy that sends neither Host nor X-Forwarded-Host
		// as the browser sees them can be spotted in the container log.
		log.Printf("goro: refused cross-site login: Origin %q, Host %q, X-Forwarded-Host %q",
			r.Header.Get("Origin"), r.Host, r.Header.Get("X-Forwarded-Host"))
		a.render(w, http.StatusForbidden, "login.html", viewData{Error: "Cross-site form submissions are not accepted."})
		return
	}
	if err := r.ParseForm(); err != nil {
		a.render(w, http.StatusBadRequest, "login.html", viewData{Error: "Malformed form submission."})
		return
	}
	username := formValue(r, "username")
	password := formValue(r, "password")

	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	guardKey := ip + "|" + username
	// Register the attempt (so parallel guesses count inflight) but do not
	// sleep yet: the delay is paid only by *failed* attempts below, so a
	// correct password is never slowed by an attacker's failures. What does
	// gate parallel guessing is the comparison permits: at most
	// loginComparePermits per account and loginGlobalComparePermits
	// server-wide at once, queued briefly, then 429 — delaying responses
	// alone would let a burst run
	// every comparison immediately.
	delay := a.guard.enter(guardKey)
	compareKey := "acct|" + username
	acctHeld := a.guard.acquireCompare(compareKey, loginComparePermits, loginCompareWait)
	globalHeld := acctHeld && a.guard.acquireCompare("global", loginGlobalComparePermits, loginCompareWait)
	releaseCompare := func() {
		if globalHeld {
			a.guard.releaseCompare("global")
			globalHeld = false
		}
		if acctHeld {
			a.guard.releaseCompare(compareKey)
			acctHeld = false
		}
	}
	if !acctHeld || !globalHeld {
		releaseCompare()
		a.guard.leave(guardKey, false)
		log.Printf("goro: login busy user=%q ip=%q", username, ip)
		a.render(w, http.StatusTooManyRequests, "login.html", viewData{Error: "Too many attempts for this account. Wait a moment and try again."})
		return
	}

	user, err := a.db.UserByUsername(username)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		releaseCompare()
		a.guard.leave(guardKey, false)
		a.render(w, http.StatusInternalServerError, "login.html", viewData{Error: "Internal error."})
		return
	}
	// An unknown username is compared against a throwaway hash, so the response
	// takes as long as a wrong password and cannot reveal which accounts exist.
	// The comparison result is ignored for unknown users below: the throwaway
	// password matching by chance must never authenticate anyone.
	found := err == nil
	hash := user.PasswordHash
	if !found {
		hash = dummyPasswordHash
	}
	// The comparison runs unconditionally (its cost is the timing cover);
	// only its meaning is discarded for unknown users.
	passwordMatches := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
	releaseCompare()
	if !found || !passwordMatches || user.Disabled {
		a.guard.leave(guardKey, false)
		// Record every failed name, invented or real: the table is keyed by
		// fixed-size digests and row-capped, and skipping unknown names
		// would make real accounts answer measurably slower than invented
		// ones from the 6th failure on — a username oracle defeating the
		// dummy-hash timing cover.
		recordErr := a.db.RecordLoginFailure(username)
		if recordErr != nil {
			// The throttle's write half must not fail silently open while
			// its read half fails closed: log it and pay the cap delay.
			log.Printf("goro: record login failure: %v", recordErr)
		}
		// Slow the failure response by the worse of the per-IP and
		// per-account schedules (the account count includes this failure).
		if accountDelay := a.accountLoginDelay(username); accountDelay > delay {
			delay = accountDelay
		}
		if recordErr != nil && delay < 8*time.Second {
			delay = 8 * time.Second
		}
		time.Sleep(delay)
		log.Printf("goro: login failure user=%q ip=%q", username, ip)
		a.render(w, http.StatusUnauthorized, "login.html", viewData{Error: "Invalid username or password."})
		return
	}
	a.guard.leave(guardKey, true)
	if err := a.db.ClearLoginFailures(username); err != nil {
		log.Printf("goro: clear login failures: %v", err)
	}
	log.Printf("goro: login success user=%q ip=%q", username, ip)

	token, err := a.db.CreateSession(user.ID)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "login.html", viewData{Error: "Internal error."})
		return
	}
	// bcrypt gave a racing password change a window to commit between the
	// lookup and this insert; do not hand out a session that outlives it.
	if !a.recheckSession(user.ID, hash, token) {
		a.render(w, http.StatusUnauthorized, "login.html", viewData{Error: "Invalid username or password."})
		return
	}
	a.setSessionCookie(w, r, token)
	if user.MustChangePassword {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// recheckSession drops a freshly minted session when the password hash changed
// or the account was disabled since login authenticated against it. Such a
// write commits between the auth lookup and the session insert, revoking every
// session that existed — not this one — unless it is dropped here.
func (a *Admin) recheckSession(userID int64, authenticatedHash, token string) bool {
	fresh, err := a.db.UserByID(userID)
	if err != nil {
		// The account vanished mid-login; the session join rejects it anyway.
		return true
	}
	if fresh.PasswordHash == authenticatedHash && !fresh.Disabled {
		return true
	}
	_ = a.db.DeleteSession(token)
	return false
}

// crossSiteLogin reports whether the request was forged by another origin.
// No Origin header means a non-browser client or an old same-origin form post;
// both are fine.
func (a *Admin) crossSiteLogin(r *http.Request) bool {
	// Fetch metadata is set by the browser and cannot be forged by a
	// cross-origin form: a plain cross-site refusal here covers every
	// Origin shape below, including serialized opaque origins.
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	if origin == "null" {
		// Serialized opaque origin: some browsers (Firefox private windows,
		// resist-fingerprinting/hardened forks) send Origin: null on
		// same-origin form POSTs even from a top-level HTTPS page, leaving
		// no host to compare. The cross-site fetch-metadata check above is
		// what stops a sandboxed cross-origin frame from using this path;
		// browsers old enough to send neither header behave like the
		// absent-Origin case (non-browser clients), which passes anyway.
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return true
	}
	if u.Host == r.Host {
		return false
	}
	if !a.trustForwardedHost {
		return true
	}
	// Behind a reverse proxy Host may hold the upstream address instead of the
	// public one (nginx rewrites it by default). The proxy reports the public
	// host in X-Forwarded-Host, which a browser cannot set on a cross-site form
	// post, so trusting it costs nothing against login CSRF — but only when
	// the operator said a trusted proxy sits in front (trustForwardedHost);
	// a direct listener must not let callers forge the header themselves.
	for host := range strings.SplitSeq(r.Header.Get("X-Forwarded-Host"), ",") {
		if strings.EqualFold(strings.TrimSpace(host), u.Host) {
			return false
		}
	}
	return true
}

// logout ends the session.
func (a *Admin) logout(w http.ResponseWriter, r *http.Request) {
	token := a.sessionToken(r)
	if token != "" {
		if err := a.db.DeleteSession(token); err != nil {
			_ = err
		}
	}
	a.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
