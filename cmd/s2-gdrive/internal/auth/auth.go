// Package auth implements "s2-gdrive auth": it sets up an OAuth client and signs in to Google Drive.
package auth

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	gdrive "github.com/mojatter/s2-gdrive"
	"golang.org/x/oauth2"
)

const consoleURL = "https://console.cloud.google.com"

// pollInterval is how often step 4 looks for the downloaded client JSON.
const pollInterval = 500 * time.Millisecond

// authenticator runs "s2-gdrive auth": it sets up an OAuth client, signs in and saves the credentials s2-gdrive reads by default.
type authenticator struct {
	p *prompter
	// dir holds client_secret.json, credentials.json and setup.json.
	dir string
	// defaultDir is where s2-gdrive server looks for credentials.json.
	defaultDir string
	// clientFile and project are the -client and -project flags.
	clientFile string
	project    string
	// searchDirs are where a browser may have saved the client JSON.
	searchDirs []string
	open       func(string) error
	login      func(ctx context.Context, c *oauthClient, p *prompter, open func(string) error) (*oauth2.Token, error)
	whoami     func(ctx context.Context, c *oauthClient, tok *oauth2.Token) (string, error)
	// verify returns the account the saved credentials sign in as.
	verify func(ctx context.Context, credentials []byte) (string, error)
}

// Run runs "s2-gdrive auth" with args, the arguments after "auth".
func Run(ctx context.Context, args []string) error {
	dir, err := gdrive.ConfigDir()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("s2-gdrive auth", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "Usage: s2-gdrive auth [flags]\n\nSets up an OAuth client in your Google Cloud project, signs in to Google Drive and saves\nthe credentials to %s, where \"s2-gdrive server\" finds them.\nRun it again to sign in again, as Google asks every 7 days while the OAuth app is in Testing.\n\nFlags:\n", filepath.Join(dir, "credentials.json"))
		fs.PrintDefaults()
	}
	a := &authenticator{
		p:          newPrompter(os.Stdin, os.Stderr),
		defaultDir: dir,
		open:       openBrowser,
		login:      login,
		whoami:     whoami,
		verify:     verifyCredentials,
	}
	fs.StringVar(&a.clientFile, "client", "", "OAuth client JSON (Desktop app) to use instead of the saved or a new one")
	fs.StringVar(&a.project, "project", "", "Google Cloud project to create the OAuth client in")
	fs.StringVar(&a.dir, "dir", dir, "directory to save the OAuth client and credentials in")
	noBrowser := fs.Bool("no-browser", false, "print URLs instead of opening a browser")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *noBrowser {
		// The URLs are printed either way.
		a.open = func(string) error { return nil }
	}
	if home, err := os.UserHomeDir(); err == nil {
		a.searchDirs = []string{filepath.Join(home, "Downloads"), filepath.Join(home, "Desktop"), home}
	}
	if wd, err := os.Getwd(); err == nil {
		a.searchDirs = append(a.searchDirs, wd)
	}
	return a.run(ctx)
}

func (a *authenticator) credentialsPath() string { return filepath.Join(a.dir, "credentials.json") }
func (a *authenticator) clientPath() string      { return filepath.Join(a.dir, "client_secret.json") }
func (a *authenticator) setupPath() string       { return filepath.Join(a.dir, "setup.json") }

func (a *authenticator) run(ctx context.Context) error {
	// -client asks for a sign-in with that client already.
	if a.clientFile == "" {
		if again, err := a.signInAgain(ctx); err != nil || !again {
			return err
		}
	}
	c, err := a.client(ctx)
	if err != nil {
		return err
	}
	tok, err := a.login(ctx, c, a.p, a.open)
	if err != nil {
		return err
	}
	if err := writeCredentials(a.credentialsPath(), c, tok); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	who := "your account"
	if email, err := a.whoami(ctx, c, tok); err != nil {
		a.p.say("\nWarning: signed in, but Drive did not answer: %v\n", err)
	} else {
		who = email
	}
	a.p.say("\nSigned in as %s. Credentials saved to %s.\n\nStart the server with:\n\n  %s\n\nIt keeps buckets as folders in the folder \"s2\" of your My Drive.\n", who, a.credentialsPath(), a.serverCommand())
	if c.projectID != "" {
		a.p.say("\nWhile the OAuth app is in Testing, Google ends this sign-in after 7 days; run s2-gdrive auth\nagain then. To stop that, press \"Publish app\" at %s\n", a.consolePage("/auth/audience", c.projectID))
	}
	return nil
}

// serverCommand is the command that starts the server on the credentials just saved.
func (a *authenticator) serverCommand() string {
	if filepath.Clean(a.dir) == filepath.Clean(a.defaultDir) {
		return "s2-gdrive server"
	}
	extra, _ := json.Marshal(map[string]string{"credentials_file": a.credentialsPath()})
	return fmt.Sprintf("S2_SERVER_EXTRA='%s' s2-gdrive server", extra)
}

// signInAgain reports whether to sign in: always without saved credentials or when Google refuses them, else only if the user asks.
func (a *authenticator) signInAgain(ctx context.Context) (bool, error) {
	b, err := os.ReadFile(a.credentialsPath())
	if err != nil {
		return true, nil
	}
	email, err := a.verify(ctx, b)
	switch {
	case err == nil:
		ok, err := a.p.confirm(fmt.Sprintf("Already signed in as %s. Sign in again?", email), false)
		if err == nil && !ok {
			a.p.say("Kept the existing sign-in.\n")
		}
		return ok, err
	case errors.Is(err, gdrive.ErrSignInExpired):
		a.p.say("The saved sign-in has expired or was revoked; signing in again.\n")
		return true, nil
	default:
		ok, cerr := a.p.confirm(fmt.Sprintf("Could not check the saved sign-in (%v). Sign in again?", err), false)
		if cerr == nil && !ok {
			a.p.say("Kept the existing sign-in.\n")
		}
		return ok, cerr
	}
}

// client returns the OAuth client from -client, the one saved earlier, a Desktop app client found on this machine, or a new one.
func (a *authenticator) client(ctx context.Context) (*oauthClient, error) {
	if a.clientFile != "" {
		return a.importClient(a.clientFile)
	}
	if b, err := os.ReadFile(a.clientPath()); err == nil {
		if c, err := parseClient(b); err == nil {
			a.p.say("Using the OAuth client saved at %s (project %s); -client picks another.\n", a.clientPath(), c.projectID)
			return c, nil
		}
	}
	// One downloaded before, perhaps by a run stopped after step 4, makes every step unnecessary.
	if found, c := newestClientJSON(a.searchDirs, "", time.Time{}); found != "" {
		ok, err := a.p.confirm(fmt.Sprintf("Found a Desktop app OAuth client of project %s at %s. Use it?", c.projectID, found), true)
		if err != nil {
			return nil, err
		}
		if ok {
			return a.importClient(found)
		}
	}
	return a.setupClient(ctx)
}

// setupState is how far an earlier run of the setup got, so another can resume it.
type setupState struct {
	Project string `json:"project"`
	// Done is the number of the last step finished.
	Done int `json:"done"`
}

func (a *authenticator) loadSetup() setupState {
	var st setupState
	if b, err := os.ReadFile(a.setupPath()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func (a *authenticator) saveSetup(st setupState) {
	if b, err := json.Marshal(st); err == nil {
		_ = writePrivate(a.setupPath(), b)
	}
}

// setupClient walks through creating a Desktop app OAuth client in the Cloud Console, one page at a time, resuming an earlier run.
func (a *authenticator) setupClient(ctx context.Context) (*oauthClient, error) {
	st := a.loadSetup()
	if st.Project != "" && (a.project == "" || a.project == st.Project) && st.Done < 4 {
		ok, err := a.p.confirm(fmt.Sprintf("Resume the setup in project %s from step %d?", st.Project, st.Done+1), true)
		if err != nil {
			return nil, err
		}
		if !ok {
			st = setupState{}
		}
	} else {
		st = setupState{}
	}
	if st.Project == "" {
		a.p.say(`Google lets an app read your Drive only once the app is registered with Google.
s2-gdrive does not come registered, so this registers it for you alone, in a
"Google Cloud project": a free container for such registrations, owned by your
Google account. No billing or credit card is involved. This is done once, in four
steps in your browser.
`)
	}
	steps := []struct {
		title string
		run   func(st *setupState) error
	}{
		{"A Google Cloud project for s2-gdrive", a.stepProject},
		{"The consent screen: what Google shows when you sign in", func(st *setupState) error {
			return a.step(a.consolePage("/auth/overview", st.Project),
				`Press "Get started" (skip if the page shows an overview already) and fill in:
  - App name: s2-gdrive, and your email as the support and contact email
  - Audience: "External" for a personal Gmail account, "Internal" for a Google Workspace account
  - Contact information: your email; then agree to the policy and press "Create"`)
		}},
		{"Who may sign in", func(st *setupState) error {
			return a.step(a.consolePage("/auth/audience", st.Project),
				`For "External": under "Test users", add the Google account whose Drive s2 will use.
Pressing "Publish app" here as well keeps the sign-in from ending after 7 days; Google
then shows an "unverified app" warning, which is fine for an app only you use.
For "Internal": nothing to do.`)
		}},
	}
	for i, s := range steps {
		if st.Done > i {
			continue
		}
		a.p.say("\n[%d/4] %s\n", i+1, s.title)
		if err := s.run(&st); err != nil {
			return nil, err
		}
		st.Done = i + 1
		a.saveSetup(st)
		// One downloaded while the steps were shown makes the rest unnecessary.
		if i > 0 {
			if found, _ := newestClientJSON(a.searchDirs, st.Project, time.Time{}); found != "" {
				a.p.say("Found the OAuth client of %s at %s.\n", st.Project, found)
				return a.finishSetup(a.importClient(found))
			}
		}
	}
	a.p.say("\n[4/4] The OAuth client: s2-gdrive's registration\n")
	return a.finishSetup(a.waitForClient(st.Project))
}

// finishSetup forgets the setup progress once its client is saved.
func (a *authenticator) finishSetup(c *oauthClient, err error) (*oauthClient, error) {
	if err == nil {
		_ = os.Remove(a.setupPath())
	}
	return c, err
}

// stepProject has the user create the project and enable the Drive API in it.
func (a *authenticator) stepProject(st *setupState) error {
	project := a.project
	if project == "" {
		// A resumed step 1 has its project already.
		project = st.Project
	}
	if project == "" {
		if err := a.step(consoleURL+"/projectcreate",
			`Sign in with your Google account if asked (and accept the terms on a first visit), then
type "s2-gdrive" as the project name and press "Create". No billing account is needed.
Under the name, the page shows the project ID it will get, such as s2-gdrive-471203;
note it down. Already made one for s2-gdrive? Type its ID instead;
`+consoleURL+`/cloud-resource-manager lists them.`); err != nil {
			return err
		}
		for project == "" {
			var err error
			if project, err = a.p.ask("Project ID", ""); err != nil {
				return err
			}
		}
	}
	st.Project = project
	a.saveSetup(*st)
	return a.step(a.consolePage("/apis/library/drive.googleapis.com", project), `Press "Enable" (skip if the page says the API is enabled already).`)
}

// step opens page with instructions and waits for Enter.
func (a *authenticator) step(page, instructions string) error {
	a.p.say("%s\n\n  %s\n", instructions, page)
	if err := a.open(page); err != nil {
		a.p.say("  (Open it yourself: %v)\n", err)
	}
	_, err := a.p.ask("Press Enter when done", "")
	return err
}

func (a *authenticator) consolePage(path, project string) string {
	return consoleURL + path + "?project=" + url.QueryEscape(project)
}

// waitForClient opens the page that creates the client and goes on as soon as its JSON is downloaded, or asks for its path after Enter.
func (a *authenticator) waitForClient(project string) (*oauthClient, error) {
	page := a.consolePage("/auth/clients/create", project)
	a.p.say(`Choose application type "Desktop app", name it s2-gdrive, and press "Create".
In the dialog that follows, press "Download JSON" before closing it: Google shows
the client secret only there, so a client closed without it has to be made again.

  %s

Waiting for the download... (press Enter to give its path instead)
`, page)
	if err := a.open(page); err != nil {
		a.p.say("  (Open it yourself: %v)\n", err)
	}
	start := time.Now()
	// downloaded imports the JSON once it appears; done is false while there is none.
	downloaded := func() (c *oauthClient, done bool, err error) {
		found, _ := newestClientJSON(a.searchDirs, project, time.Time{})
		if found == "" {
			found, _ = newestClientJSON(a.searchDirs, "", start)
		}
		if found == "" {
			return nil, false, nil
		}
		a.p.say("Found %s.\n", found)
		c, err = a.importClient(found)
		if err != nil {
			a.p.say("%v\n", err)
			c, err = a.askClientPath("")
		}
		return c, true, err
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	lines := a.p.lines()
	for {
		if c, done, err := downloaded(); done {
			return c, err
		}
		select {
		case l, ok := <-lines:
			if !ok || l.err != nil {
				// No one can answer any more; a download that has just landed still counts.
				if c, done, err := downloaded(); done {
					return c, err
				}
				return nil, fmt.Errorf("read answer: %w", io.EOF)
			}
			return a.askClientPath(l.s)
		case <-ticker.C:
		}
	}
}

// askClientPath imports the client JSON at path, asking for one until it loads.
func (a *authenticator) askClientPath(path string) (*oauthClient, error) {
	for {
		if path != "" {
			c, err := a.importClient(path)
			if err == nil {
				return c, nil
			}
			a.p.say("%v\nTry again, or press Ctrl+C to stop.\n", err)
		}
		var err error
		if path, err = a.p.ask("Path to the downloaded client JSON (client_secret_*.json; dragging the file here works)", ""); err != nil {
			return nil, err
		}
	}
}

// newestClientJSON returns the newest client_secret_*.json in dirs that is a Desktop app client modified after since, of project unless it is empty.
func newestClientJSON(dirs []string, project string, since time.Time) (string, *oauthClient) {
	var newest string
	var newestClient *oauthClient
	var newestTime time.Time
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(dir, "client_secret_*.json"))
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil || info.ModTime().Before(since) || info.ModTime().Before(newestTime) {
				continue
			}
			b, err := os.ReadFile(m) // #nosec G304 -- a file in the user's own folders
			if err != nil {
				continue
			}
			c, err := parseClient(b)
			if err != nil || (project != "" && c.projectID != project) {
				continue
			}
			newest, newestClient, newestTime = m, c, info.ModTime()
		}
	}
	return newest, newestClient
}

// importClient checks the client JSON at path and saves a copy in the config dir.
func (a *authenticator) importClient(path string) (*oauthClient, error) {
	path = cleanPath(path)
	b, err := os.ReadFile(path) // #nosec G304 -- the user names the file
	if err != nil {
		return nil, fmt.Errorf("read the OAuth client: %w", err)
	}
	c, err := parseClient(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := writePrivate(a.clientPath(), c.raw); err != nil {
		return nil, fmt.Errorf("save the OAuth client: %w", err)
	}
	a.p.say("Saved the OAuth client to %s.\n", a.clientPath())
	return c, nil
}

// cleanPath undoes how a terminal pastes a dragged file: surrounding quotes, or spaces escaped with "\\"; "~/" is the home directory.
func cleanPath(path string) string {
	path = strings.TrimSpace(path)
	if len(path) >= 2 && (path[0] == '"' || path[0] == '\'') && path[len(path)-1] == path[0] {
		path = path[1 : len(path)-1]
	} else {
		path = strings.ReplaceAll(path, "\\ ", " ")
	}
	return expandHome(path)
}

func expandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

// openBrowser opens url in the default browser.
func openBrowser(url string) error {
	name, args := "xdg-open", []string{url}
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", url}
	}
	return exec.Command(name, args...).Start() //nolint:gosec // a fixed opener given a URL as a single argument
}

// prompter asks questions on a terminal.
// One goroutine reads its input, so a line arriving while nobody waits for it is kept for the next reader rather than lost.
type prompter struct {
	out io.Writer
	in  chan line
}

// line is one line of input, without its newline, or the error that ended the input.
type line struct {
	s   string
	err error
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	p := &prompter{out: out, in: make(chan line)}
	go func() {
		defer close(p.in)

		r := bufio.NewReader(in)
		for {
			s, err := r.ReadString('\n')
			// A last line without a newline is still a line.
			if errors.Is(err, io.EOF) && s != "" {
				err = nil
			}
			p.in <- line{s: strings.TrimRight(s, "\r\n"), err: err}
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *prompter) say(format string, args ...any) {
	_, _ = fmt.Fprintf(p.out, format, args...)
}

// lines delivers the input line by line to a select; it is closed once the input ends.
func (p *prompter) lines() <-chan line {
	return p.in
}

// line reads one line.
func (p *prompter) line() (string, error) {
	l, ok := <-p.in
	if !ok {
		return "", io.EOF
	}
	return l.s, l.err
}

// ask returns the answer to question, or def when the answer is empty.
func (p *prompter) ask(question, def string) (string, error) {
	if def != "" {
		p.say("%s [%s]: ", question, def)
	} else {
		p.say("%s: ", question)
	}
	s, err := p.line()
	if err != nil {
		return "", fmt.Errorf("read answer: %w", err)
	}
	if s = strings.TrimSpace(s); s == "" {
		return def, nil
	}
	return s, nil
}

func (p *prompter) confirm(question string, def bool) (bool, error) {
	hint := "y/N"
	if def {
		hint = "Y/n"
	}
	s, err := p.ask(question+" ["+hint+"]", "")
	if err != nil {
		return false, err
	}
	switch strings.ToLower(s) {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	}
	return false, nil
}
