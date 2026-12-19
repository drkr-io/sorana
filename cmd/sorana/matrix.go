package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"golang.org/x/term"
	"maunium.net/go/mautrix/id"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/matrix"
)

// ssoRedirect is where the homeserver sends the browser after an SSO
// login. Nothing needs to listen there: the operator copies the
// loginToken parameter from the address bar.
const ssoRedirect = "http://localhost/"

// matrixLogin provisions the Matrix adapter's device: a new device of the
// assistant's user, cross-signed with the user's recovery key.
func matrixLogin(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs, path := flags("matrix login", stderr)
	sso := fs.Bool("sso", false, "log in through single sign-on with a login token instead of a password")
	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), `Usage: sorana matrix login [-config PATH] [-sso]

Logs in a new device of the assistant's Matrix user (matrix.user_id) and
verifies it with the user's recovery key, which is read once from the
terminal (or one line of stdin) and never stored. Cross-signing must
already be set up; it is never reset. The device's access token, device
ID and crypto store key go to a 0600 file in matrix.data_dir.

The password comes from matrix.password, else the terminal or stdin.
With -sso, open the printed URL, sign in, and paste the loginToken value
from the address bar of the page it redirects to.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := parse(fs, args); err != nil {
		return err
	}
	c, err := config.Load(*path)
	if err != nil {
		return err
	}
	m := c.Matrix
	if m == nil {
		return fmt.Errorf("config %s: no matrix section", *path)
	}
	in := newPrompter(stdin, stderr)

	var login matrix.Login
	switch {
	case *sso:
		_, _ = fmt.Fprintf(stderr, "Open this URL, sign in as %s, then copy the loginToken parameter from the address bar:\n  %s\n",
			m.UserID, strings.TrimSuffix(m.Homeserver, "/")+"/_matrix/client/v3/login/sso/redirect?redirectUrl="+url.QueryEscape(ssoRedirect))
		if login.Token, err = in.secret("Login token: "); err != nil {
			return err
		}
	case m.Password != nil:
		s, err := m.Password.Resolve()
		if err != nil {
			return fmt.Errorf("matrix.password: %w", err)
		}
		login.Password = s.Reveal()
	default:
		if login.Password, err = in.secret(fmt.Sprintf("Password for %s: ", m.UserID)); err != nil {
			return err
		}
	}

	creds, err := matrix.Provision(ctx, matrix.ProvisionOptions{
		Homeserver:      m.Homeserver,
		UserID:          id.UserID(m.UserID),
		DeviceName:      m.DeviceName,
		Login:           login,
		RecoveryKey:     func() (string, error) { return in.secret("Recovery key: ") },
		DataDir:         m.DataDir,
		StorePath:       m.CryptoStorePath(),
		CredentialsPath: m.CredentialsPath(),
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "Logged in %s and cross-signed it. Credentials: %s\n", creds, m.CredentialsPath())
	return err
}

// prompter reads secrets from a terminal without echo, or line by line
// from a non-terminal stdin.
type prompter struct {
	out io.Writer
	tty *os.File
	r   *bufio.Reader
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return &prompter{out: out, tty: f}
	}
	return &prompter{out: out, r: bufio.NewReader(in)}
}

// secret prompts for one non-empty value.
func (p *prompter) secret(prompt string) (string, error) {
	name := strings.TrimSuffix(prompt, ": ")
	var s string
	if p.tty != nil {
		_, _ = fmt.Fprint(p.out, prompt)
		b, err := term.ReadPassword(int(p.tty.Fd()))
		_, _ = fmt.Fprintln(p.out)
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", strings.ToLower(name), err)
		}
		s = string(b)
	} else {
		line, err := p.r.ReadString('\n')
		if err != nil && (!errors.Is(err, io.EOF) || line == "") {
			return "", fmt.Errorf("reading %s from stdin: %w", strings.ToLower(name), err)
		}
		s = line
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("%s is empty", strings.ToLower(name))
	}
	return s, nil
}
