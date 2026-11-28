package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	gdrive "github.com/mojatter/s2-gdrive"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

// loginTimeout bounds the wait for the browser.
const loginTimeout = 10 * time.Minute

// oauthClient is a Desktop app OAuth client downloaded from the Cloud Console.
type oauthClient struct {
	config    *oauth2.Config
	projectID string
	raw       []byte
}

// parseClient reads a client JSON, accepting only a Desktop app ("installed") client: its loopback redirect needs no registration.
func parseClient(b []byte) (*oauthClient, error) {
	var head struct {
		Installed *struct {
			ProjectID string `json:"project_id"`
		} `json:"installed"`
		Web json.RawMessage `json:"web"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return nil, fmt.Errorf("not an OAuth client JSON: %w", err)
	}
	if head.Installed == nil {
		if head.Web != nil {
			return nil, errors.New(`this is a "Web application" client; create one of type "Desktop app"`)
		}
		return nil, errors.New(`not an OAuth client JSON: no "installed" section`)
	}
	cfg, err := google.ConfigFromJSON(b, drive.DriveScope)
	if err != nil {
		return nil, err
	}
	return &oauthClient{config: cfg, projectID: head.Installed.ProjectID, raw: b}, nil
}

// loginResult is a redirect from Google, by the loopback server or pasted by the user.
type loginResult struct {
	code string
	err  error
}

// login signs in through the browser and returns a token carrying a refresh token.
// The browser comes back to a loopback port; one on another machine cannot reach it, so the address it fails to load may be pasted instead.
func login(ctx context.Context, c *oauthClient, p *prompter, open func(string) error) (*oauth2.Token, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for the sign-in redirect: %w", err)
	}
	cfg := *c.config
	cfg.RedirectURL = fmt.Sprintf("http://%s/", ln.Addr())
	state, err := randomString()
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	verifier := oauth2.GenerateVerifier()
	// ApprovalForce asks again, so Google issues a refresh token even to an account that signed in before.
	authURL := cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier))

	results := make(chan loginResult, 4)
	srv := &http.Server{Handler: callbackHandler(state, results), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	p.say("\nSign in with the Google account whose Drive s2 will use:\n\n  %s\n\n", authURL)
	if err := open(authURL); err != nil {
		p.say("(Could not open a browser: %v. Open the URL above yourself.)\n", err)
	}
	p.say("Waiting for Google... If the browser is on another machine, it ends on an address starting with\n%s that does not load; paste that address here and press Enter.\n", cfg.RedirectURL)

	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()

	lines := p.lines()
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("sign-in: %w", ctx.Err())
		case l, ok := <-lines:
			// Without input, only the browser can still answer.
			if !ok || l.err != nil {
				lines = nil
				continue
			}
			if pasted := strings.TrimSpace(l.s); pasted != "" {
				code, err := parseRedirect(pasted, state)
				results <- loginResult{code: code, err: err}
			}
		case r := <-results:
			if r.err != nil {
				p.say("%v\n", r.err)
				if errors.Is(r.err, errDenied) {
					return nil, r.err
				}
				continue
			}
			tok, err := cfg.Exchange(ctx, r.code, oauth2.VerifierOption(verifier))
			if err != nil {
				return nil, fmt.Errorf("sign-in: exchange the code: %w", err)
			}
			if tok.RefreshToken == "" {
				return nil, errors.New("sign-in: Google returned no refresh token; remove s2-gdrive at https://myaccount.google.com/permissions and run auth again")
			}
			return tok, nil
		}
	}
}

// errDenied is a sign-in the user declined on Google's page.
var errDenied = errors.New("sign-in was declined")

// parseRedirect returns the code in a redirect URL from Google, checking its state.
func parseRedirect(raw, state string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("not the redirect address: %w", err)
	}
	q := u.Query()
	// State first, so only Google's redirect for this run can end the sign-in.
	if q.Get("state") != state {
		return "", errors.New("that address belongs to another sign-in attempt; use the one from this run")
	}
	if e := q.Get("error"); e != "" {
		return "", fmt.Errorf("%w: %s", errDenied, e)
	}
	code := q.Get("code")
	if code == "" {
		return "", errors.New("that address has no code; paste the whole address the browser ended on")
	}
	return code, nil
}

// callbackHandler takes Google's redirect to the loopback port.
func callbackHandler(state string, results chan<- loginResult) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		code, err := parseRedirect(r.URL.String(), state)
		results <- loginResult{code: code, err: err}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<p>s2-gdrive: %s</p>", html.EscapeString(err.Error()))
			return
		}
		_, _ = fmt.Fprint(w, "<p>s2-gdrive is signed in. You can close this tab and return to the terminal.</p>")
	})
}

func randomString() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// writeCredentials saves the sign-in as an authorized_user file, readable only by its owner.
func writeCredentials(path string, c *oauthClient, tok *oauth2.Token) error {
	b, err := json.MarshalIndent(map[string]string{
		"type":          "authorized_user",
		"client_id":     c.config.ClientID,
		"client_secret": c.config.ClientSecret,
		"refresh_token": tok.RefreshToken,
	}, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(path, b)
}

// writePrivate writes b to path with mode 0600, replacing it only once the write succeeds.
func writePrivate(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// verifyCredentials returns the account a saved authorized_user file signs in as; a sign-in Google refuses wraps gdrive.ErrSignInExpired.
func verifyCredentials(ctx context.Context, b []byte) (string, error) {
	var saved struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(b, &saved); err != nil {
		return "", err
	}
	c := &oauthClient{config: &oauth2.Config{ClientID: saved.ClientID, ClientSecret: saved.ClientSecret, Endpoint: google.Endpoint, Scopes: []string{drive.DriveScope}}}
	email, err := whoami(ctx, c, &oauth2.Token{RefreshToken: saved.RefreshToken})
	return email, mapRefreshError(err)
}

// mapRefreshError wraps Google's invalid_grant, a refresh token that expired or was revoked, as gdrive.ErrSignInExpired.
func mapRefreshError(err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
		return fmt.Errorf("%w: %w", gdrive.ErrSignInExpired, err)
	}
	return err
}

// whoami returns the email address of the account tok signs in as.
func whoami(ctx context.Context, c *oauthClient, tok *oauth2.Token) (string, error) {
	svc, err := drive.NewService(ctx, option.WithTokenSource(c.config.TokenSource(ctx, tok)))
	if err != nil {
		return "", err
	}
	about, err := svc.About.Get().Fields("user(emailAddress)").Context(ctx).Do()
	if err != nil {
		return "", err
	}
	return about.User.EmailAddress, nil
}
