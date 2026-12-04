package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	authorizeURL = "https://linear.app/oauth/authorize"
	// The OAuth app's registered callback. Linear matches it exactly, so the
	// port is fixed rather than picked at random.
	callbackPort = 47821
	redirectURI  = "http://localhost:47821/callback"
	scopes       = "read,write"

	keychainService = "herdr-linear"
)

// Seams for tests: the endpoints, the browser, and the secret store.
var (
	tokenURL    = "https://api.linear.app/oauth/token"
	revokeURL   = "https://api.linear.app/oauth/revoke"
	browse      = openBrowser
	noBrowser   = remoteSession
	readStore   = loadTokens
	writeStore  = saveTokens
	removeStore = deleteTokens
)

// httpClient is used for every call to Linear. The timeout bounds a stalled
// connection, proxy or TLS handshake, so the popup never hangs on one.
var httpClient = &http.Client{Timeout: 30 * time.Second}

// errSignedOut means there are no usable credentials: sign in again.
var errSignedOut = errors.New("not signed in to Linear")

type tokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

// ── storage: platform_darwin.go / platform_linux.go ──────────────────────────
//
// Each workspace's tokens are one item in the system's secret store: service
// herdr-linear, account account(workspace ID). loadTokens, saveTokens and
// deleteTokens are per platform; a missing item is errSignedOut.

// ── access: hand out a valid access token, refreshing when due ────────────────

func fresh(t *tokens) bool { return time.Until(t.ExpiresAt) > 5*time.Minute }

func accessToken(ctx context.Context, cfg config, acct string, forceRefresh bool) (string, error) {
	t, err := readStore(acct)
	if err != nil {
		return "", err
	}
	if !forceRefresh && fresh(t) {
		return t.AccessToken, nil
	}

	// Linear rotates the refresh token on every use. Two processes refreshing
	// at once (two popups, or a retry) could each store a generation, and the
	// older one written last would be dead a day later. So refreshes take
	// turns, and whoever waited re-reads first: if the tokens changed while it
	// waited, someone else already refreshed, and those are the ones to use.
	unlock, err := lockTokens(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	cur, err := readStore(acct)
	if err != nil {
		return "", err
	}
	if (cur.AccessToken != t.AccessToken || !forceRefresh) && fresh(cur) {
		return cur.AccessToken, nil
	}
	nt, err := refreshLocked(ctx, cfg, acct, cur)
	if err != nil {
		return "", err
	}
	return nt.AccessToken, nil
}

// refreshLocked spends cur's refresh token for a new pair and stores it. The
// caller holds the token lock.
func refreshLocked(ctx context.Context, cfg config, acct string, cur *tokens) (*tokens, error) {
	nt, err := refreshGrant(ctx, cfg, cur)
	if err != nil {
		return nil, err
	}
	if err := writeStore(acct, nt); err != nil {
		return nil, err
	}
	return nt, nil
}

// refreshGrant spends cur's refresh token for a new pair, without storing it.
func refreshGrant(ctx context.Context, cfg config, cur *tokens) (*tokens, error) {
	if cur.RefreshToken == "" {
		return nil, errSignedOut
	}
	if err := cfg.requireClientID(); err != nil {
		return nil, err
	}
	resp, err := postToken(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {cur.RefreshToken},
		"client_id":     {cfg.ClientID},
	})
	if err != nil {
		return nil, err
	}
	return resp.toTokens(cur.RefreshToken), nil
}

// lockWait bounds how long a process waits for another's token change.
var lockWait = 15 * time.Second

// lockTokens takes the lock that every change to the stored tokens goes
// through (refresh, sign-in, sign-out), shared by all herdr-linear processes,
// and returns its release. It gives up after lockWait, or when ctx ends,
// rather than waiting forever on a stuck process; and if the lock can't be
// taken at all, that's an error, not a silent unlocked change.
func lockTokens(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, fmt.Errorf("token lock: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(stateDir(), "token.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("token lock: %w", err)
	}
	deadline := time.Now().Add(lockWait)
	for {
		// Checked first: a cancelled command must not go on to change the
		// tokens just because the lock happened to be free.
		if ctx.Err() != nil {
			f.Close()
			return nil, ctx.Err()
		}
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("token lock: %w", err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("another herdr-linear is busy updating your Linear sign-in; try again in a moment")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *tokenResponse) toTokens(previousRefresh string) *tokens {
	refresh := r.RefreshToken
	if refresh == "" {
		refresh = previousRefresh
	}
	expires := r.ExpiresIn
	if expires <= 0 {
		expires = 24 * 3600
	}
	return &tokens{AccessToken: r.AccessToken, RefreshToken: refresh, ExpiresAt: time.Now().Add(time.Duration(expires) * time.Second)}
}

type oauthError struct {
	Status int
	Code   string
	Desc   string
}

func (e *oauthError) Error() string {
	if e.Desc != "" {
		return fmt.Sprintf("Linear OAuth %d: %s (%s)", e.Status, e.Code, e.Desc)
	}
	return fmt.Sprintf("Linear OAuth %d: %s", e.Status, e.Code)
}

func postToken(ctx context.Context, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
			Desc  string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &e)
		if e.Error == "invalid_grant" {
			// The refresh token was revoked or expired: only a new sign-in helps.
			return nil, errSignedOut
		}
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(body))
		}
		return nil, &oauthError{res.StatusCode, clean(e.Error, false), clean(e.Desc, false)}
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" {
		return nil, fmt.Errorf("Linear OAuth: unexpected token response")
	}
	return &tr, nil
}

// ── sign in: authorization code + PKCE through a loopback callback ────────────

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// loginUI is whoever watches a sign-in: the popup, or the login command.
type loginUI struct {
	// status reports a progress line.
	status func(string)
	// link hands over the page to approve access on, once, saying whether a
	// browser was opened on it. Without one (over SSH, say) it's up to you
	// to open it, on any computer.
	link func(authURL string, opened bool)
	// pasted carries addresses you paste: the one Linear sent the browser
	// back to. On a computer other than this one that page can't load, but
	// its address holds the code, so pasting it finishes the sign-in.
	pasted <-chan string
}

// pasteHint explains the paste, for a browser on another computer.
const pasteHint = "After you approve, the browser goes to a localhost page. If that page doesn't load (the browser is on another computer), copy its address and paste it here."

func (ui loginUI) say(s string) {
	if ui.status != nil {
		ui.status(s)
	}
}

// callbackResult reads Linear's answer from the callback's query. ours is
// false when it isn't the answer to this sign-in (another state, a stale
// tab, a foreign link): that's to be ignored, not taken as a failure.
func callbackResult(q url.Values, state string) (code string, ours bool, err error) {
	switch {
	case q.Get("state") != state:
		return "", false, nil
	case q.Get("error") != "":
		return "", true, fmt.Errorf("Linear declined the sign-in: %s", clean(q.Get("error"), false))
	case q.Get("code") == "":
		return "", true, errors.New("Linear sent no authorization code")
	}
	return q.Get("code"), true, nil
}

// errPasted means a pasted address isn't the one this sign-in sent you to.
var errPasted = errors.New("that isn't the address Linear sent you back to for this sign-in: paste the whole address of the page you landed on after approving (it starts with " + redirectURI + ")")

// pastedResult reads Linear's answer from a pasted address. Whitespace is
// dropped throughout, so an address copied off several lines still reads.
// The state must match, like the callback's: otherwise pasting someone
// else's link could sign you in to their workspace.
func pastedResult(s, state string) (string, error) {
	s = strings.Join(strings.Fields(s), "")
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	q, err := url.ParseQuery(s)
	if err != nil {
		return "", errPasted
	}
	// The sign-in link itself carries the state too (ctrl+y copies it, so
	// it's an easy paste to make): without a code or an error, it isn't the
	// answer, whatever its state.
	if q.Get("code") == "" && q.Get("error") == "" {
		return "", errPasted
	}
	code, ours, err := callbackResult(q, state)
	if !ours {
		return "", errPasted
	}
	return code, err
}

// login runs the browser sign-in and stores the result under the workspace it
// was for, adding it to the ones you're signed in to.
func login(ctx context.Context, cfg config, ui loginUI) (workspace, error) {
	// Before you approve anything: a sign-in that can't be kept should say
	// so now, not after the browser.
	if err := cfg.requireClientID(); err != nil {
		return workspace{}, err
	}
	if err := canStore(); err != nil {
		return workspace{}, err
	}
	verifier := randomToken(48)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := randomToken(24)

	// "localhost" may resolve to either loopback family in the browser, so
	// listen on both; IPv4 is required, IPv6 best-effort.
	v4, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", callbackPort))
	if err != nil {
		return workspace{}, fmt.Errorf("can't listen on port %d for the sign-in callback (another sign-in open?): %w", callbackPort, err)
	}
	listeners := []net.Listener{v4}
	if v6, err := net.Listen("tcp", fmt.Sprintf("[::1]:%d", callbackPort)); err == nil {
		listeners = append(listeners, v6)
	}

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		var res result
		var ours bool
		res.code, ours, res.err = callbackResult(r.URL.Query(), state)
		if !ours {
			// Not our request (or a stale tab): ignore it and keep waiting.
			http.Error(w, "Unknown sign-in request. Start again from herdr.", http.StatusBadRequest)
			return
		}
		// herdr finishes the sign-in after this (the token exchange, the
		// keyring), so the page claims no more than Linear's approval.
		msg := "Linear approved access. You can close this tab: herdr finishes signing in, and says so if anything goes wrong."
		if res.err != nil {
			msg = "Sign-in failed: " + res.err.Error()
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>herdr · Linear</title>`+
			`<body style="font:16px system-ui;margin:4rem auto;max-width:32rem">%s</body>`, html.EscapeString(msg))
		// Sent before the result is handed over: once it is, sign-in may
		// finish and stop the server before the browser has its page.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case done <- res:
		default:
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	for _, l := range listeners {
		go func(l net.Listener) { _ = srv.Serve(l) }(l)
	}
	defer func() {
		// Gracefully, so a page still being sent isn't cut off.
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(sctx) != nil {
			srv.Close()
		}
	}()

	q := url.Values{
		"client_id":             {cfg.ClientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"scope":                 {scopes},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		// Linear's consent screen every time, even for scopes already
		// granted: it's where you choose which workspace to sign in to.
		"prompt": {"consent"},
	}
	authURL := authorizeURL + "?" + q.Encode()
	// Over SSH, or with no display, a browser would open (if at all) where
	// you can't see it, or take over the terminal: so don't try.
	opened := false
	if !noBrowser() {
		ui.say("Opening Linear in your browser…")
		opened = browse(authURL) == nil
	}
	if ui.link != nil {
		ui.link(authURL, opened)
	}
	ui.say("Waiting for you to approve access in the browser…")

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var res result
wait:
	for {
		select {
		case res = <-done:
			break wait
		case p := <-ui.pasted:
			code, err := pastedResult(p, state)
			if errors.Is(err, errPasted) {
				ui.say(err.Error())
				continue
			}
			res = result{code, err}
			ui.say("Signing in…")
			break wait
		case <-ctx.Done():
			return workspace{}, errors.New("sign-in timed out or was cancelled")
		}
	}
	if res.err != nil {
		return workspace{}, res.err
	}

	tr, err := postToken(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"redirect_uri":  {redirectURI},
		"client_id":     {cfg.ClientID},
		"code_verifier": {verifier},
	})
	if err != nil {
		return workspace{}, err
	}
	w, err := whoami(ctx, cfg, tr.AccessToken)
	if err != nil {
		return workspace{}, fmt.Errorf("signed in, but couldn't tell which workspace: %w", err)
	}
	unlock, err := lockTokens(ctx)
	if err != nil {
		return workspace{}, err
	}
	defer unlock()
	// Listed first: a workspace listed without tokens only asks you to sign
	// in again, but tokens nothing lists could never be signed out of.
	if err := updateIndexLocked(func(ix *workspaceIndex) { ix.add(w) }); err != nil {
		return workspace{}, err
	}
	return w, writeStore(account(w.ID), tr.toTokens(""))
}

// overSSH says this runs in an SSH session, so a browser opened here isn't
// in front of you.
func overSSH() bool {
	return os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != ""
}

// errNotSignedIn: logout found nothing to sign out of.
var errNotSignedIn = errors.New("not signed in")

// logout signs out of the workspace named by which (its URL key or name), or
// of every one when which is empty, including a sign-in from before 0.3.
// A workspace whose sign-out fails stays signed in; the others still go.
//
// It holds the token lock throughout and reads the workspaces under it, so
// a sign-in being moved to its workspace meanwhile is either all done, and
// signed out of here, or not started, and gone with the old sign-in.
func logout(ctx context.Context, cfg config, which string, local bool) ([]string, error) {
	unlock, err := lockTokens(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ix, err := readIndexLocked()
	if err != nil {
		return nil, err
	}
	var targets []workspace
	if which != "" {
		w, err := ix.find(which)
		if err != nil {
			return nil, err
		}
		targets = append(targets, *w)
	} else {
		targets = append(targets, ix.Workspaces...)
		targets = append(targets, workspace{Name: "Linear"}) // a sign-in from before 0.3, if any
	}
	var done []string
	var errs []error
	for _, w := range targets {
		switch err := logoutLocked(ctx, cfg, w, local); {
		case errors.Is(err, errNotSignedIn):
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", w.Name, err))
		default:
			done = append(done, w.Name)
		}
	}
	if len(done) == 0 && len(errs) == 0 {
		return nil, errNotSignedIn
	}
	return done, errors.Join(errs...)
}

// logoutLocked revokes the grant at Linear, then forgets the tokens and the
// workspace. The caller holds the token lock, so a refresh, sign-in or
// migration elsewhere can't write tokens back in between, or leave tokens
// the index no longer lists. If Linear can't be reached or refuses, nothing
// is forgotten, so signing out can be retried, rather than leaving a grant
// alive with no local way to end it. local forgets without revoking. A zero
// w is the sign-in from before 0.3.
func logoutLocked(ctx context.Context, cfg config, w workspace, local bool) error {
	acct := legacyAccount
	if w.ID != "" {
		acct = account(w.ID)
	}
	forget := func() error {
		if w.ID == "" {
			return nil
		}
		dropListCache(w.ID) // its issues' titles go with it
		return updateIndexLocked(func(ix *workspaceIndex) { ix.remove(w.ID) })
	}
	t, err := readStore(acct)
	switch {
	case errors.Is(err, errUnreachable):
		// Signed out as far as can be seen here, but a keyring that can't be
		// reached may hold a sign-in: unlisting it would leave that one with
		// nothing to sign out of it.
		if w.ID == "" {
			return errNotSignedIn
		}
		return fmt.Errorf("%w. Sign out where your keyring is (your desktop session), so what's kept there is revoked too", err)
	case errors.Is(err, errSignedOut):
		// Listed but with no tokens: nothing to revoke, so just unlist it.
		if err := forget(); err != nil {
			return err
		}
		return errNotSignedIn
	case err != nil && !local:
		return err
	case err != nil:
		// Unreadable (a token file others can read, say): nothing here can
		// revoke it, but --local only forgets, and can do that.
	}
	if !local {
		save := func(nt *tokens) error { return writeStore(acct, nt) }
		if err := revokeLocked(ctx, cfg, t, save); err != nil {
			return fmt.Errorf("couldn't revoke access at Linear (%w). You're still signed in; try again, or `logout --local` to only forget the tokens here", err)
		}
		// A second sign-in kept apart (in a file, made over SSH while the
		// keyring was out of reach) is a grant of its own: it goes too.
		if stray := strayTokens(acct); stray != nil {
			if err := revokeLocked(ctx, cfg, stray, nil); err != nil {
				return fmt.Errorf("revoked the sign-in in your keyring, but couldn't revoke the one in %s (%w); try again, or `logout --local` to only forget it", tokenFile(acct), err)
			}
		}
	}
	if err := removeStore(acct); err != nil {
		return err
	}
	return forget()
}

// revokeLocked ends the grant: revoking the refresh token ends the whole
// grant, with an access token (refreshed first if it expired) to authorize
// the call. Only a 2xx from Linear counts as revoked. save keeps a refreshed
// pair, nil for a copy nothing reads. The caller holds the token lock.
func revokeLocked(ctx context.Context, cfg config, t *tokens, save func(*tokens) error) error {
	access := t.AccessToken
	if !fresh(t) {
		nt, err := refreshGrant(ctx, cfg, t)
		if err == nil && save != nil {
			// Stored as soon as it's spent: if revoking then fails, the
			// sign-in still works, and signing out can be tried again.
			err = save(nt)
		}
		if errors.Is(err, errSignedOut) {
			// invalid_grant doesn't prove the grant is over: the token may
			// belong to another OAuth app (a changed client_id). Only a
			// revoke Linear confirms counts.
			return errors.New("Linear wouldn't refresh the sign-in (invalid_grant), so revoking it can't be confirmed")
		} else if err != nil {
			return err
		}
		t, access = nt, nt.AccessToken
	}
	token, hint := t.RefreshToken, "refresh_token"
	if token == "" {
		token, hint = access, "access_token"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revokeURL,
		strings.NewReader(url.Values{"token": {token}, "token_type_hint": {hint}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+access)
	res, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	// 400 is Linear's "unable to revoke" and 401 "unable to authenticate":
	// neither says the grant is gone, so neither lets the tokens be forgotten.
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("Linear answered HTTP %d", res.StatusCode)
}
