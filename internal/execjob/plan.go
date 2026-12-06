package execjob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// templateRe matches {{os}}, {{arch}} and {{hash "path"}}.
var templateRe = regexp.MustCompile(`\{\{\s*(os|arch|hash\s+"([^"]*)")\s*\}\}`)

// Plan computes the cache step of a hosted stub (`ciproxy exec --plan`, §7.2)
// for job on the given platform, reading hashed files from repoDir:
//
//	key         = ciproxy-<job>-<os>-<arch>-<hex sha256 of the rendered entry keys, each followed by "\n">
//	restoreKey  = ciproxy-<job>-<os>-<arch>-
//	paths       = the union of every entry's paths, as written, in first-seen order
//
// so a lockfile bump misses key but restores the previous cache through
// restoreKey. job is job.Name. Each entry key is a template with three forms:
// {{os}}, {{arch}} and {{hash "path"}} (the hex sha256 of that one file under
// repoDir; path is slash-separated, relative, and may not leave repoDir). An
// unknown template, or a hashed file that cannot be read, is an error. A job
// without cache entries yields empty strings and no error: the stub has no
// cache step.
func Plan(job manifest.Job, osName, arch, repoDir string) (key, restoreKey string, paths []string, err error) {
	if len(job.Cache) == 0 {
		return "", "", nil, nil
	}
	root, err := os.OpenRoot(repoDir) // confines {{hash}} to the repository
	if err != nil {
		return "", "", nil, fmt.Errorf("execjob: plan: %w", err)
	}
	defer root.Close()
	sum := sha256.New()
	for i, c := range job.Cache {
		rendered, err := renderKey(c.Key, osName, arch, root)
		if err != nil {
			return "", "", nil, fmt.Errorf("execjob: plan: cache[%d].key: %w", i, err)
		}
		io.WriteString(sum, rendered+"\n")
		for _, p := range c.Paths {
			if !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	restoreKey = fmt.Sprintf("ciproxy-%s-%s-%s-", job.Name, osName, arch)
	return restoreKey + hex.EncodeToString(sum.Sum(nil)), restoreKey, paths, nil
}

func renderKey(tmpl, osName, arch string, root *os.Root) (string, error) {
	var err error
	out := templateRe.ReplaceAllStringFunc(tmpl, func(m string) string {
		sub := templateRe.FindStringSubmatch(m)
		switch {
		case sub[1] == "os":
			return osName
		case sub[1] == "arch":
			return arch
		}
		h, herr := hashFile(root, sub[2])
		err = errors.Join(err, herr)
		return h
	})
	if err == nil && strings.Contains(out, "{{") {
		err = fmt.Errorf("unknown template in %q", tmpl)
	}
	return out, err
}

// hashFile is the hex sha256 of one file of the repository, named by a
// slash-separated relative path.
func hashFile(root *os.Root, path string) (string, error) {
	if !fs.ValidPath(path) || path == "." {
		return "", fmt.Errorf("hash %q: not a relative path inside the repository", path)
	}
	f, err := root.Open(path)
	if err != nil {
		return "", fmt.Errorf("hash %q: %w", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash %q: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// HostPlatform returns the platform this process runs on, in the manifest's
// vocabulary (runtime.GOOS "darwin" is "macos").
func HostPlatform() (osName, arch string) {
	osName = runtime.GOOS
	if osName == "darwin" {
		osName = "macos"
	}
	return osName, runtime.GOARCH
}
