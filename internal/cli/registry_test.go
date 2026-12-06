package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// R6-3 run registry, through the real commands and a real hub.

// detach submits `run fast --detach args…` and returns the run ID.
func detach(t *testing.T, r *rig, args ...string) string {
	t.Helper()
	code, stdout, stderr := r.run(append([]string{"fast", "--detach"}, args...)...)
	id := strings.TrimSpace(stdout)
	if code != 0 || len(id) != wire.IDLen {
		t.Fatalf("run fast --detach %v: exit %d, stdout %q, stderr %s", args, code, stdout, stderr)
	}
	return id
}

func TestRun_TitleFlagsBeatEnvironment(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	r.vendor.SetJob("fast", mock.Script{Duration: time.Hour})
	t.Setenv(envRunTitle, "title from the environment")
	t.Setenv(envRunDescription, "description from the environment\nsecond line")

	for _, tc := range []struct {
		name, title, desc string
		args              []string
	}{
		{"environment only", "title from the environment", "description from the environment\nsecond line", nil},
		{"flags beat the environment", "title from the flag", "line one\nline two",
			[]string{"--title", "title from the flag", "--description", "line one\nline two"}},
		{"one flag, the other from the environment", "title from the flag", "description from the environment\nsecond line",
			[]string{"--title", "title from the flag"}},
		{"an empty flag still beats the environment", "", "description from the environment\nsecond line",
			[]string{"--title", ""}},
	} {
		run := r.view(detach(t, r, append([]string{"--no-supersede"}, tc.args...)...))
		if run.Title != tc.title || run.Description != tc.desc || run.Client != "dev" {
			t.Errorf("%s: title %q, description %q, client %q; want %q, %q, dev", tc.name, run.Title, run.Description, run.Client, tc.title, tc.desc)
		}
	}

	// A text the hub would refuse is refused here, before anything is sent.
	t.Setenv(envRunTitle, "")
	for _, args := range [][]string{
		{"fast", "--title", "two\nlines"},
		{"fast", "--title", strings.Repeat("x", wire.MaxTitleBytes+1)},
		{"fast", "--description", "bell\a"},
		{"--attach", "r1", "--title", "x"},
	} {
		if code, _, stderr := r.run(args...); code != 64 || !strings.Contains(stderr, "--") {
			t.Errorf("run %q: exit %d, stderr %s; want 64 naming the flag", args, code, stderr)
		}
	}
}

func TestRun_RequireTitleExits64NamingTitle(t *testing.T) {
	r := newRig(t, "require_title: true")
	newRepo(t, testManifest)
	r.vendor.SetJob("fast", mock.Script{Duration: time.Hour})
	t.Setenv(envRunTitle, "")

	code, _, stderr := r.run("fast")
	if code != 64 || !strings.Contains(stderr, "--title") {
		t.Fatalf("untitled run on a require_title hub: exit %d, stderr %s; want 64 naming --title", code, stderr)
	}
	if st, err := r.client.status(t.Context()); err != nil || len(st.Runs) != 0 {
		t.Fatalf("status after the refusal: %d runs, %v; want none", len(st.Runs), err)
	}
	if run := r.view(detach(t, r, "--title", "titled")); run.Title != "titled" {
		t.Fatalf("titled run = %+v", run)
	}
}

func TestStatus_ShowsTitle(t *testing.T) {
	r := newRig(t)
	newRepo(t, testManifest)
	r.vendor.SetJob("fast", mock.Script{Duration: time.Hour})
	t.Setenv(envRunTitle, "")
	t.Setenv(envRunDescription, "")
	long := "migrate the session store to the new schema, then rerun the flaky suite"
	id := detach(t, r, "--title", long, "--description", "why: first line\nsecond line")

	code, stdout, stderr := invoke(Status)
	if code != 0 {
		t.Fatalf("status: exit %d, stderr %s", code, stderr)
	}
	line := ""
	for _, l := range strings.Split(stdout, "\n") {
		if strings.Contains(l, id) {
			line = l
		}
	}
	shown := truncate(long, statusTitleRunes)
	if !strings.Contains(line, string(wire.RunActive)) || !strings.HasSuffix(line, shown) ||
		!strings.HasSuffix(shown, "…") || strings.Contains(stdout, long) {
		t.Fatalf("status line for the active run %s = %q, want it to end with the truncated title %q", id, line, shown)
	}

	code, stdout, _ = invoke(Status, "--json")
	var st wire.Status
	if err := jsonDecode(stdout, &st); code != 0 || err != nil || len(st.Runs) != 1 {
		t.Fatalf("status --json: exit %d, %v, %s", code, err, stdout)
	}
	if got := st.Runs[0]; got.Title != long || got.Description != "why: first line\nsecond line" || got.Client != "dev" {
		t.Fatalf("status --json run = %+v", got)
	}

	code, stdout, _ = invoke(Status, id)
	for _, want := range []string{"title: " + long, "client dev", "    why: first line\n    second line"} {
		if code != 0 || !strings.Contains(stdout, want) {
			t.Fatalf("status %s: exit %d, missing %q in\n%s", id, code, want, stdout)
		}
	}
}
