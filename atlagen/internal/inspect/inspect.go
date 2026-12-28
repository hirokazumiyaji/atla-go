// Package inspect loads the Atlas schema text that the parser reads: from
// standard input, from a file, or by running `atlas schema inspect`.
package inspect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// maxStderr caps how much of atlas's stderr is carried in an error.
const maxStderr = 4096

// Source describes where the schema text comes from.
type Source struct {
	// Schema is "" or "-" (read Stdin), an Atlas URL (anything containing
	// "://", inspected with the atlas CLI), or a file path.
	Schema string
	// DevURL is passed to atlas as --dev-url when Schema is an Atlas URL.
	// It is ignored for the other sources.
	DevURL string
	// Dir is the working directory of the atlas subprocess and the base
	// for a relative file path. Empty means the current directory.
	Dir string
	// Stdin is read when Schema is "" or "-".
	Stdin io.Reader
}

// IsURL reports whether schema is an Atlas URL rather than a file path.
func IsURL(schema string) bool {
	return strings.Contains(schema, "://")
}

// Load returns the raw schema text for src. It fails with "empty schema
// input" when the source yields nothing but whitespace.
func Load(ctx context.Context, src Source) ([]byte, error) {
	var (
		data []byte
		err  error
	)
	switch {
	case src.Schema == "" || src.Schema == "-":
		data, err = readStdin(ctx, src.Stdin)
	case IsURL(src.Schema):
		data, err = runAtlas(ctx, src)
	default:
		data, err = readFile(ctx, src)
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("empty schema input")
	}
	return data, nil
}

// readAll runs read in a goroutine so that cancellation can interrupt a read
// blocked on a terminal, a pipe or a named pipe. If read does not return, its
// goroutine stays blocked and the CLI exits after reporting the cancellation.
func readAll(ctx context.Context, what string, read func() ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := read()
		done <- result{data: data, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: %w", what, ctx.Err())
	case res := <-done:
		if res.err != nil {
			return nil, fmt.Errorf("%s: %w", what, res.err)
		}
		return res.data, nil
	}
}

func readStdin(ctx context.Context, r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, errors.New("reading schema from stdin: no input stream")
	}
	return readAll(ctx, "reading schema from stdin", func() ([]byte, error) {
		return io.ReadAll(r)
	})
}

func readFile(ctx context.Context, src Source) ([]byte, error) {
	path := src.Schema
	if src.Dir != "" && !filepath.IsAbs(path) {
		path = filepath.Join(src.Dir, path)
	}
	return readAll(ctx, fmt.Sprintf("reading schema file %q", path), func() ([]byte, error) {
		return os.ReadFile(path)
	})
}

func runAtlas(ctx context.Context, src Source) ([]byte, error) {
	path, err := exec.LookPath("atlas")
	if err != nil {
		return nil, errors.New("atlas CLI not found on PATH; install it from https://atlasgo.io or pass a schema file or '-' for stdin")
	}
	args := []string{"schema", "inspect", "-u", src.Schema}
	if src.DevURL != "" {
		args = append(args, "--dev-url", src.DevURL)
	}
	var stdout bytes.Buffer
	stderr := &cappedBuffer{max: maxStderr}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = src.Dir
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	// A killed atlas may leave grandchildren holding the pipes; do not wait
	// for them forever.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("atlas schema inspect canceled: %w", ctxErr)
		}
		msg := redactStderr(strings.TrimSpace(stderr.buf.String()), src.Schema, src.DevURL)
		if len(msg) > maxStderr {
			msg = strings.ToValidUTF8(msg[:maxStderr], "")
		}
		if msg == "" {
			return nil, fmt.Errorf("atlas schema inspect failed: %w", err)
		}
		return nil, fmt.Errorf("atlas schema inspect failed: %w: %s", err, msg)
	}
	return stdout.Bytes(), nil
}

// cappedBuffer keeps the first max bytes written and discards the rest. It
// bounds the memory a chatty atlas can use; the error prints at most maxStderr
// bytes anyway.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (w *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := w.max - w.buf.Len(); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		w.buf.Write(p)
	}
	return n, nil
}

// redactStderr masks the password of every database URL passed to atlas.
// Atlas may echo those URLs in connection errors, including URLs that net/url
// rejects and fragments such as `invalid port ":secret" after host`, so the
// credentials are split out by hand.
func redactStderr(msg string, urls ...string) string {
	for _, raw := range urls {
		userinfo, password, ok := credentialParts(raw)
		if !ok {
			continue
		}
		colon := strings.IndexByte(userinfo, ':')
		username, maskedUser := userinfo[:colon], userinfo[:colon]+":xxxxx"

		// Complete URL occurrences.
		msg = strings.ReplaceAll(msg, "://"+userinfo, "://"+maskedUser)

		// A URL cut off by the stderr cap has no closing '@'; mask every
		// remaining marker, including one after an already-redacted URL.
		marker := "://" + username + ":"
		redactedURL := "://" + maskedUser
		for search := 0; ; {
			i := strings.Index(msg[search:], marker)
			if i < 0 {
				break
			}
			i += search
			if strings.HasPrefix(msg[i:], redactedURL) {
				search = i + len(redactedURL)
				continue
			}
			start := i + len(marker)
			end := strings.IndexAny(msg[start:], " \t\r\n\"'")
			if end < 0 {
				end = len(msg) - start
			}
			msg = msg[:start] + "xxxxx" + msg[start+end:]
			search = start + len("xxxxx")
		}

		// Atlas and net/url may echo the raw password, its URL-decoded form
		// (DSN `p%40ssword` → `p@ssword`), or a re-encoded variant.
		forms := passwordForms(password)
		for _, form := range forms {
			msg = strings.ReplaceAll(msg, ":"+form, ":xxxxx")
			// Bare forms need length so a one-byte password like "e" does not
			// rewrite unrelated text such as "encoding".
			if len(form) >= 3 {
				msg = strings.ReplaceAll(msg, form, "xxxxx")
			}
		}

		// A URL-escape error echoes "%xx" from the password. Run after the
		// full-form replaces so "%40" cannot turn "p%40ssword" into
		// "pxxxxxssword" before the whole secret is masked.
		for _, form := range forms {
			for i := 0; i < len(form); i++ {
				if form[i] != '%' {
					continue
				}
				frag := form[i:]
				if len(frag) > 3 {
					frag = frag[:3]
				}
				msg = strings.ReplaceAll(msg, frag, "xxxxx")
			}
		}
	}
	return msg
}

// passwordForms returns the configured password and every URL-decoded or
// URL-encoded variant Atlas or net/url might echo. Empty strings are omitted;
// callers must still avoid bare-replacing trivial short forms.
func passwordForms(password string) []string {
	if password == "" {
		return nil
	}
	seen := map[string]struct{}{password: {}}
	forms := []string{password}
	add := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		forms = append(forms, s)
	}
	addEscapes := func(s string) {
		add(url.PathEscape(s))
		add(url.QueryEscape(s))
	}
	if dec, err := url.PathUnescape(password); err == nil {
		add(dec)
		addEscapes(dec)
	}
	if dec, err := url.QueryUnescape(password); err == nil {
		add(dec)
		addEscapes(dec)
	}
	addEscapes(password)
	// Longer forms first so a replace of "p%40ssword" is not spoiled by a
	// earlier "%40" fragment rewrite that would leave "pxxxxxssword".
	sort.Slice(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })
	return forms
}

// credentialParts returns the "user:password" part of a URL and its password.
// It works without net/url so a URL Atlas rejects is still redacted. A
// misplaced delimiter can push '@' out of the authority; the raw URL still has
// to contain an '@' for the part before the colon to be credentials.
func credentialParts(raw string) (userinfo, password string, ok bool) {
	i := strings.Index(raw, "://")
	if i < 0 {
		return "", "", false
	}
	rest := raw[i+3:]
	authority := rest
	if j := strings.IndexAny(authority, "/?#"); j >= 0 {
		authority = authority[:j]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		if !strings.Contains(rest, "@") {
			return "", "", false
		}
		at = len(authority)
	}
	userinfo = authority[:at]
	colon := strings.IndexByte(userinfo, ':')
	if colon < 0 || colon == len(userinfo)-1 {
		return "", "", false
	}
	return userinfo, userinfo[colon+1:], true
}
