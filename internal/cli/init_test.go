package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
)

func TestInit_SkeletonIsValidManifest(t *testing.T) {
	// A repository whose directory name needs sanitizing into a project name.
	dir := filepath.Join(t.TempDir(), "My Example_App")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	sub := filepath.Join(dir, "pkg")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub) // from a subdirectory: the manifest still goes to the repository root

	code, stdout, stderr := invoke(Init)
	if code != 0 {
		t.Fatalf("init: exit %d, stderr %s", code, stderr)
	}
	path := filepath.Join(dir, manifestFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no manifest at the repository root: %v (stdout %q)", err, stdout)
	}
	m, err := manifest.Parse(data)
	if err != nil {
		t.Fatalf("the skeleton is not a valid manifest: %v\n%s", err, data)
	}
	if m.Project != "my-example-app" {
		t.Errorf("project %q, want one derived from the directory: my-example-app", m.Project)
	}
	for _, target := range []string{"fast", "all"} {
		if _, err := m.Expand(target); err != nil {
			t.Errorf("target %s does not expand: %v", target, err)
		}
	}

	// It refuses to overwrite, and --force does.
	if err := os.WriteFile(path, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := invoke(Init); code != 64 || !strings.Contains(stderr, "--force") {
		t.Fatalf("second init: exit %d, stderr %q; want 64 naming --force", code, stderr)
	}
	if got, _ := os.ReadFile(path); string(got) != "mine\n" {
		t.Fatalf("init overwrote the manifest: %q", got)
	}
	if code, _, stderr := invoke(Init, "--force"); code != 0 {
		t.Fatalf("init --force: exit %d, stderr %s", code, stderr)
	}
	if got, _ := os.ReadFile(path); string(got) != string(data) {
		t.Fatalf("init --force wrote %q, want the skeleton", got)
	}

	// Outside a repository there is nowhere to put it.
	t.Chdir(t.TempDir())
	if code, _, _ := invoke(Init); code != 64 {
		t.Errorf("init outside a repository: exit %d, want 64", code)
	}
}

func TestInit_StubFlagsAreWired(t *testing.T) {
	for args, want := range map[string]string{
		"--stub github-actions": "--stub needs --install",
		"--install release":     "--install applies to --stub",
	} {
		code, _, stderr := invoke(Init, strings.Fields(args)...)
		if code != 64 || !strings.Contains(stderr, want) {
			t.Errorf("init %s: exit %d, stderr %q, want 64 and %q", args, code, stderr, want)
		}
	}
}

func TestInit_LocalWritesConfigOnce(t *testing.T) {
	home := filepath.Join(t.TempDir(), "ciproxy-home") // does not exist yet
	t.Setenv("CIPROXY_HOME", home)
	t.Setenv("CIPROXY_TOKEN", "") // the generated token must be what the client resolves
	t.Setenv("CIPROXY_HUB_URL", "")

	code, stdout, stderr := invoke(Init, "--local")
	if code != 0 {
		t.Fatalf("init --local: exit %d, stderr %s", code, stderr)
	}
	cfgPath := filepath.Join(home, "config.yaml")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("the written config does not load: %v", err)
	}
	if cfg.Hub.Listen != "127.0.0.1:7878" || cfg.Client.Hub != "http://127.0.0.1:7878" || len(cfg.Hub.Clients) != 1 ||
		len(cfg.Providers) != 1 || cfg.Providers[0].Type != config.TypeWorker || cfg.Worker == nil || cfg.Worker.ID != cfg.Providers[0].ID {
		t.Fatalf("config: %+v", cfg)
	}

	// Generated tokens: resolvable, long enough, distinct, shared by the client and the hub's client list,
	// and by the worker block and its provider entry.
	client, err := cfg.Resolve(cfg.Client.Token)
	if err != nil {
		t.Fatal(err)
	}
	hubSide, err := cfg.Resolve(cfg.Hub.Clients[0].Token)
	if err != nil {
		t.Fatal(err)
	}
	workerTok, err := cfg.Resolve(cfg.Worker.Token)
	if err != nil {
		t.Fatal(err)
	}
	providerTok, err := cfg.Resolve(cfg.Providers[0].Token)
	if err != nil {
		t.Fatal(err)
	}
	if len(client) < 6 || len(workerTok) < 6 || client == workerTok || client != hubSide || workerTok != providerTok {
		t.Fatalf("tokens: client %d bytes, worker %d bytes, equal %v", len(client), len(workerTok), client == workerTok)
	}
	// Never printed, never in the config file itself.
	cfgBytes, _ := os.ReadFile(cfgPath)
	for _, tok := range []string{client, workerTok} {
		if strings.Contains(stdout+stderr, tok) || strings.Contains(string(cfgBytes), tok) {
			t.Fatal("a generated token was printed or written into config.yaml")
		}
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{cfgPath, filepath.Join(home, localClientToken), filepath.Join(home, localWorkerToken)} {
			if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v, %v; want 0600", p, st.Mode().Perm(), err)
			}
		}
	}
	// The client commands can use it as it is.
	if c, err := loadClient(); err != nil || c.token != client || c.base.String() != "http://127.0.0.1:7878" {
		t.Errorf("loadClient: %+v, %v", c, err)
	}

	// A second init, with or without --force, leaves everything as it is.
	for _, args := range [][]string{{"--local"}, {"--local", "--force"}} {
		before := snapshotDir(t, home)
		if code, _, stderr := invoke(Init, args...); code != 64 {
			t.Fatalf("init %v again: exit %d, stderr %q; want 64", args, code, stderr)
		}
		if after := snapshotDir(t, home); after != before {
			t.Fatalf("init %v again changed the config home", args)
		}
	}

	// An existing config of the user's is never touched, even when no token exists yet.
	other := filepath.Join(t.TempDir(), "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CIPROXY_HOME", other)
	if err := os.WriteFile(filepath.Join(other, "config.yaml"), []byte("hub: {listen: 127.0.0.1:9}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := invoke(Init, "--local"); code != 64 {
		t.Fatalf("init --local over a user's config: exit %d, want 64", code)
	}
	if entries, _ := os.ReadDir(other); len(entries) != 1 {
		t.Fatalf("init --local left files beside the user's config: %v", entries)
	}
}

// snapshotDir is the names and contents of every file under dir, as one string.
func snapshotDir(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		b.WriteString(p + "\x00" + string(data) + "\x00")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}
