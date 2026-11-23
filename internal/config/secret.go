package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// MinSecretBytes is the shortest secret value that can be redacted from logs
// (§6.3). Shorter values are refused.
const MinSecretBytes = 6

const cmdTimeout = 30 * time.Second

var errBadRef = errors.New("not a secret reference; want env:NAME, file:PATH or cmd:COMMAND")

// checkRefSyntax reports whether ref has a known scheme and a non-empty body.
// Its error never echoes ref: a literal credential pasted by mistake must not
// reach an error message or a log (I8).
func checkRefSyntax(ref string) error {
	scheme, arg, ok := strings.Cut(ref, ":")
	if !ok || arg == "" || (scheme != "env" && scheme != "file" && scheme != "cmd") {
		return errBadRef
	}
	return nil
}

// Resolve returns the value a secret reference points to:
//
//	env:NAME     the environment variable NAME
//	file:PATH    the file's content, trimmed; PATH is relative to the config
//	             home unless absolute; the file must not be readable by group or
//	             others (mode 0600 on unix)
//	cmd:COMMAND  stdout of COMMAND run by the platform shell, trimmed
//
// An unset or empty value is an error, and so is a value shorter than
// MinSecretBytes: every credential is redacted from logs (§6.3), and a value
// that short cannot be. Errors name the reference's source (variable name,
// file path) but never carry a value.
func (c *Config) Resolve(ref string) (string, error) {
	if err := checkRefSyntax(ref); err != nil {
		return "", err
	}
	getenv, home := c.getenv, c.home
	if getenv == nil {
		getenv = os.Getenv
	}
	if home == "" {
		home = homeFrom(getenv)
	}
	scheme, arg, _ := strings.Cut(ref, ":")
	var val string
	switch scheme {
	case "env":
		if val = strings.TrimSpace(getenv(arg)); val == "" {
			return "", fmt.Errorf("environment variable %s is unset or empty", arg)
		}
	case "file":
		b, err := readPrivateFile(filepath.Join(home, arg), arg)
		if err != nil {
			return "", err
		}
		val = string(b)
	case "cmd":
		out, err := runCmd(arg)
		if err != nil {
			return "", err
		}
		val = out
	}
	if val = strings.TrimSpace(val); val == "" {
		return "", fmt.Errorf("%s secret reference resolved to an empty value", scheme)
	}
	if len(val) < MinSecretBytes {
		return "", fmt.Errorf("%s secret reference: value is shorter than %d bytes and cannot be redacted", scheme, MinSecretBytes)
	}
	return val, nil
}

// readPrivateFile reads path after checking its mode; given is the path as written.
func readPrivateFile(path, given string) ([]byte, error) {
	if filepath.IsAbs(given) {
		path = given
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := checkPrivate(f, path); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

// CheckPrivateFile refuses a key file that group or others can access (§6.2).
// The hub also calls it on tls.key.
func CheckPrivateFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return checkPrivate(f, path)
}

// checkPrivate requires a regular file with no group or other permission bits
// (0600, or stricter). Windows file modes carry no unix permission bits (Go
// reports a fixed 0666 or 0444) and access is governed by ACLs, which this
// package does not read, so the mode check is skipped there.
func checkPrivate(f *os.File, path string) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", path)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s: mode %04o is too open, want 0600", path, fi.Mode().Perm())
	}
	return nil
}

// runCmd runs command through the platform shell and returns its stdout.
// Stderr is discarded and the command line is not echoed: either may hold a secret.
func runCmd(command string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", command)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("cmd secret reference timed out")
		}
		return "", fmt.Errorf("cmd secret reference failed: %w", err)
	}
	return out.String(), nil
}

// ValidateSecrets resolves every `secrets:` source; Resolve refuses a value
// shorter than MinSecretBytes, which the scrubber could not redact (§6.3). It is a
// separate pass from Validate so a config validates without its secrets.
func (c *Config) ValidateSecrets() error {
	names := make([]string, 0, len(c.Secrets))
	for n := range c.Secrets {
		names = append(names, n)
	}
	sort.Strings(names)
	var errs []error
	for _, n := range names {
		if _, err := c.Resolve(c.Secrets[n].Source); err != nil {
			errs = append(errs, fmt.Errorf("secrets.%s: %w", n, err))
		}
	}
	return errors.Join(errs...)
}
