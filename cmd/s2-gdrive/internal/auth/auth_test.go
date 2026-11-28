package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	gdrive "github.com/mojatter/s2-gdrive"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// testAuthenticator answers the prompts with input and records the pages it opens and the sign-ins it runs.
type testAuthenticator struct {
	*authenticator
	out    *strings.Builder
	opened []string
	logins int
	// downloads is the one folder searched for the client JSON.
	downloads string
}

// projectClientJSON is a Desktop app client JSON of project.
func projectClientJSON(project string) []byte {
	return bytes.Replace(clientJSON("https://oauth2.example/token"), []byte(`"proj"`), []byte(strconv.Quote(project)), 1)
}

func newTestAuthenticator(t *testing.T, input string) *testAuthenticator {
	t.Helper()
	out := &strings.Builder{}
	ta := &testAuthenticator{out: out, downloads: t.TempDir()}
	dir := filepath.Join(t.TempDir(), "conf")
	ta.authenticator = &authenticator{
		p:          newPrompter(strings.NewReader(input), out),
		dir:        dir,
		defaultDir: dir,
		searchDirs: []string{ta.downloads},
		open: func(u string) error {
			ta.opened = append(ta.opened, u)
			return nil
		},
		login: func(context.Context, *oauthClient, *prompter, func(string) error) (*oauth2.Token, error) {
			ta.logins++
			return &oauth2.Token{RefreshToken: "rt"}, nil
		},
		whoami: func(context.Context, *oauthClient, *oauth2.Token) (string, error) { return "me@example.com", nil },
		verify: func(context.Context, []byte) (string, error) { return "me@example.com", nil },
	}
	return ta
}

// download saves the client JSON of project where the browser would.
func (ta *testAuthenticator) download(t *testing.T, name, project string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(ta.downloads, name), projectClientJSON(project), 0o600))
}

func TestAuthSetsUpClient(t *testing.T) {
	page := func(path, project string) string { return path + "?project=" + project }
	allPages := func(project string) []string {
		return []string{"/projectcreate", page("/apis/library/drive.googleapis.com", project), page("/auth/overview", project), page("/auth/audience", project), page("/auth/clients/create", project)}
	}
	testCases := []struct {
		caseName string
		project  string
		// setup is the progress an earlier run saved.
		setup *setupState
		// downloadOn is the page on which the browser saves the client JSON.
		downloadOn string
		// input answers the prompts in order.
		input     string
		wantPages []string
	}{
		{
			caseName:   "from scratch",
			downloadOn: "/auth/clients/create",
			input:      "\nmy-proj\n\n\n\n",
			wantPages:  allPages("my-proj"),
		},
		{
			caseName:   "project from -project",
			project:    "my-proj",
			downloadOn: "/auth/clients/create",
			input:      "\n\n\n",
			wantPages:  allPages("my-proj")[1:],
		},
		{
			caseName:   "client downloaded during step 3",
			downloadOn: "/auth/audience",
			input:      "\nmy-proj\n\n\n\n",
			wantPages:  allPages("my-proj")[:4],
		},
		{
			caseName:   "resumed at step 1",
			setup:      &setupState{Project: "my-proj"},
			downloadOn: "/auth/clients/create",
			input:      "\n\n\n\n",
			wantPages:  allPages("my-proj")[1:],
		},
		{
			caseName:   "resumed at step 3",
			setup:      &setupState{Project: "my-proj", Done: 2},
			downloadOn: "/auth/clients/create",
			input:      "\n\n",
			wantPages:  allPages("my-proj")[3:],
		},
		{
			caseName:   "resume declined",
			setup:      &setupState{Project: "old-proj", Done: 2},
			downloadOn: "/auth/clients/create",
			input:      "n\n\nmy-proj\n\n\n\n",
			wantPages:  allPages("my-proj"),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			ta := newTestAuthenticator(t, tc.input)
			ta.project = tc.project
			if tc.setup != nil {
				ta.saveSetup(*tc.setup)
			}
			ta.open = func(p string) error {
				ta.opened = append(ta.opened, p)
				if strings.Contains(p, tc.downloadOn) {
					u, err := url.Parse(p)
					require.NoError(t, err)
					ta.download(t, "client_secret_new.json", u.Query().Get("project"))
				}
				return nil
			}
			require.NoError(t, ta.run(context.Background()), ta.out.String())

			want := make([]string, len(tc.wantPages))
			for i, p := range tc.wantPages {
				want[i] = consoleURL + p
			}
			require.Equal(t, want, ta.opened)
			saved, err := os.ReadFile(ta.clientPath())
			require.NoError(t, err)
			require.Contains(t, string(saved), `"my-proj"`)
			creds, err := os.ReadFile(ta.credentialsPath())
			require.NoError(t, err)
			require.Contains(t, string(creds), `"refresh_token": "rt"`)
			require.Contains(t, ta.out.String(), "Signed in as me@example.com")
			_, err = os.Stat(ta.setupPath())
			require.ErrorIs(t, err, os.ErrNotExist, "the progress is forgotten once the client is saved")
		})
	}
}

// Steps are saved as they finish, so a run stopped in step 4 resumes there.
func TestAuthSavesProgress(t *testing.T) {
	ta := newTestAuthenticator(t, "\nmy-proj\n\n\n\n")
	require.Error(t, ta.run(context.Background()), "the input ends while step 4 waits")
	require.Equal(t, setupState{Project: "my-proj", Done: 3}, ta.loadSetup())
}

func TestAuthClientPathAtStep4(t *testing.T) {
	elsewhere := filepath.Join(t.TempDir(), "my client.json")
	require.NoError(t, os.WriteFile(elsewhere, projectClientJSON("my-proj"), 0o600))
	testCases := []struct {
		caseName string
		// answer is typed while step 4 waits for the download.
		answer string
	}{
		{caseName: "path typed while waiting", answer: elsewhere + "\n"},
		{caseName: "Enter, a missing path, then the dragged file", answer: "\n/no/such.json\n'" + elsewhere + "'\n"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			// The first line resumes the setup at step 4.
			ta := newTestAuthenticator(t, "\n"+tc.answer)
			ta.saveSetup(setupState{Project: "my-proj", Done: 3})
			c, err := ta.setupClient(context.Background())
			require.NoError(t, err, ta.out.String())
			require.Equal(t, "my-proj", c.projectID)
		})
	}
}

func TestAuthSignInAgain(t *testing.T) {
	testCases := []struct {
		caseName  string
		verifyErr error
		input     string
		wantLogin bool
	}{
		{caseName: "valid, kept", input: "\n"},
		{caseName: "valid, signed in again", input: "y\n", wantLogin: true},
		{caseName: "expired", verifyErr: fmt.Errorf("%w: invalid_grant", gdrive.ErrSignInExpired), wantLogin: true},
		{caseName: "unknown, kept", verifyErr: errors.New("no network"), input: "\n"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			ta := newTestAuthenticator(t, tc.input)
			require.NoError(t, writePrivate(ta.clientPath(), projectClientJSON("proj")))
			require.NoError(t, writePrivate(ta.credentialsPath(), []byte(`{"refresh_token":"old"}`)))
			ta.verify = func(context.Context, []byte) (string, error) { return "me@example.com", tc.verifyErr }

			require.NoError(t, ta.run(context.Background()), ta.out.String())
			require.Equal(t, tc.wantLogin, ta.logins == 1)
			// The saved client is used without asking.
			require.Empty(t, ta.opened)
			creds, err := os.ReadFile(ta.credentialsPath())
			require.NoError(t, err)
			require.Equal(t, tc.wantLogin, strings.Contains(string(creds), `"rt"`))
		})
	}
}

// A client found on the machine is offered before any step.
func TestAuthFindsClientFirst(t *testing.T) {
	ta := newTestAuthenticator(t, "\n")
	ta.download(t, "client_secret_other.json", "other-proj")
	require.NoError(t, ta.run(context.Background()), ta.out.String())
	require.Empty(t, ta.opened)
	require.Contains(t, ta.out.String(), "project other-proj")
	require.Equal(t, 1, ta.logins)
}

func TestAuthClientFlag(t *testing.T) {
	testCases := []struct {
		caseName string
		signedIn bool
	}{
		{caseName: "not signed in"},
		// -client signs in again without asking.
		{caseName: "signed in", signedIn: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			ta := newTestAuthenticator(t, "")
			if tc.signedIn {
				require.NoError(t, os.MkdirAll(ta.dir, 0o700))
				require.NoError(t, os.WriteFile(ta.credentialsPath(), []byte(`{"type":"authorized_user"}`), 0o600))
			}
			ta.clientFile = filepath.Join(t.TempDir(), "client.json")
			require.NoError(t, os.WriteFile(ta.clientFile, clientJSON("https://oauth2.example/token"), 0o600))
			require.NoError(t, ta.run(context.Background()), ta.out.String())
			require.Equal(t, 1, ta.logins)
			info, err := os.Stat(ta.clientPath())
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			b, err := os.ReadFile(ta.credentialsPath())
			require.NoError(t, err)
			require.Contains(t, string(b), `"rt"`)
		})
	}
}

func TestAuthServerCommand(t *testing.T) {
	testCases := []struct {
		caseName string
		otherDir bool
		want     string
	}{
		{caseName: "default dir", want: "  s2-gdrive server\n"},
		{caseName: "other dir", otherDir: true, want: "  S2_SERVER_EXTRA='{\"credentials_file\":"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			ta := newTestAuthenticator(t, "")
			if tc.otherDir {
				ta.defaultDir = t.TempDir()
			}
			ta.clientFile = filepath.Join(t.TempDir(), "client.json")
			require.NoError(t, os.WriteFile(ta.clientFile, clientJSON("https://oauth2.example/token"), 0o600))
			require.NoError(t, ta.run(context.Background()), ta.out.String())
			require.Contains(t, ta.out.String(), tc.want)
			if tc.otherDir {
				require.Contains(t, ta.out.String(), ta.credentialsPath())
			}
		})
	}
}

func TestNewestClientJSON(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for name, f := range map[string]struct {
		age  time.Duration
		body []byte
	}{
		"client_secret_old.json":   {age: time.Hour, body: projectClientJSON("p1")},
		"client_secret_a.json":     {age: 2 * time.Second, body: projectClientJSON("p2")},
		"client_secret_b.json":     {age: time.Second, body: []byte(`{"web":{}}`)},
		"not_a_client_secret.json": {body: projectClientJSON("p1")},
	} {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, f.body, 0o600))
		require.NoError(t, os.Chtimes(p, now.Add(-f.age), now.Add(-f.age)))
	}
	testCases := []struct {
		caseName string
		project  string
		since    time.Time
		want     string
	}{
		// A Web application client is not one s2-gdrive can use.
		{caseName: "newest Desktop app client", since: now.Add(-time.Minute), want: "client_secret_a.json"},
		{caseName: "none since the start", since: now.Add(time.Minute)},
		{caseName: "of a project, however old", project: "p1", want: "client_secret_old.json"},
		{caseName: "of a project with none", project: "p3"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			got, c := newestClientJSON([]string{t.TempDir(), dir}, tc.project, tc.since)
			if tc.want == "" {
				require.Empty(t, got)
				require.Nil(t, c)
				return
			}
			require.Equal(t, filepath.Join(dir, tc.want), got)
			require.NotNil(t, c)
		})
	}
}

func TestCleanPath(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	testCases := []struct {
		caseName string
		in       string
		want     string
	}{
		{caseName: "plain", in: " /a/b.json ", want: "/a/b.json"},
		{caseName: "double quoted", in: `"/a b/c.json"`, want: "/a b/c.json"},
		{caseName: "single quoted", in: `'/a b/c.json'`, want: "/a b/c.json"},
		{caseName: "escaped spaces", in: `/a\ b/c.json`, want: "/a b/c.json"},
		{caseName: "home", in: "~/c.json", want: filepath.Join(home, "c.json")},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			require.Equal(t, tc.want, cleanPath(tc.in))
		})
	}
}

func TestPrompter(t *testing.T) {
	testCases := []struct {
		caseName string
		input    string
		def      bool
		want     bool
	}{
		{caseName: "default yes", input: "\n", def: true, want: true},
		{caseName: "default no", input: "\n", want: false},
		{caseName: "yes", input: "Yes\n", want: true},
		{caseName: "anything else", input: "maybe\n", def: true, want: false},
		{caseName: "no newline", input: "y", want: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			p := newPrompter(strings.NewReader(tc.input), &strings.Builder{})
			got, err := p.confirm("ok?", tc.def)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// A select that stops waiting for input loses no line: the next reader gets it.
func TestPrompterKeepsLines(t *testing.T) {
	p := newPrompter(strings.NewReader("a\nb\n"), &strings.Builder{})
	select {
	case l := <-p.lines():
		require.Equal(t, "a", l.s)
	case <-time.After(time.Second):
		t.Fatal("no line")
	}
	got, err := p.line()
	require.NoError(t, err)
	require.Equal(t, "b", got)
	_, err = p.line()
	require.Error(t, err)
}
