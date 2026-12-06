package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// I8 after hosted runs: a vendor that echoes the credential it was sent into
// its error bodies (the careless case) must leave no provider token,
// publication token or signed URL in the SQLite file or its WAL: not in
// handle_json, err_msg, remote_json or provider_health.last_error.
func TestStore_NoCredentialInHandleOrError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the rejecting remote is a POSIX hook script")
	}
	h := newHostedHarness(t)
	h.addGitHub("gha", 50)
	h.reportVia("gha")
	h.gh.set(func(g *fakeGitHub) {
		g.echoToken = true
		g.statusCode["ciproxy/fast"] = 500 // the status route fails too, with the token echoed
	})
	h.start()
	settle()
	ctx := context.Background()

	// 1. The artifact download fails every try: the run passes, incomplete, and
	//    every failed try's error text goes through the hub.
	h.gh.set(func(g *fakeGitHub) { g.zipFail = -1 })
	r1 := h.submit(h.published(neverManifest, nil), "fast", "main")
	if run := h.finished(r1); run.State != wire.RunPassed {
		t.Fatalf("run 1: %s", run.State)
	}
	if at := h.attempts(r1); len(at) != 1 || at[0].ArtifactsState != wire.ArtifactsIncomplete || h.gh.zipFailed == 0 {
		t.Fatalf("attempts %+v, failed downloads %d", at, h.gh.zipFailed)
	}

	// 2. The dispatch is refused: the attempt's err_msg and the provider's
	//    last_error are built from a body that holds the token.
	h.gh.set(func(g *fakeGitHub) { g.zipFail, g.dispatchCode = 0, 422 })
	r2 := h.submit(h.published(neverManifest, map[string]string{"n": "2"}), "fast", "main")
	if run := h.finished(r2); run.State != wire.RunErrored {
		t.Fatalf("run 2: %s", run.State)
	}
	if at := h.attempts(r2); len(at) != 1 || at[0].ErrMsg == "" || h.gh.dispatchCount() != 2 {
		t.Fatalf("attempts %+v, dispatches %d", at, h.gh.dispatchCount())
	}
	h.gh.set(func(g *fakeGitHub) { g.dispatchCode = 0 })

	// 3. The remote refuses the hub's push and its message holds the
	//    publication token: runs.remote_json carries the scrubbed rejection.
	hook := "#!/bin/sh\nwhile read old new ref; do\n  case \"$ref\" in refs/heads/_ciproxy/*)\n" +
		"    echo 'denied for " + pushToken + "' >&2; exit 1;;\n  esac\ndone\n"
	if err := os.WriteFile(filepath.Join(h.remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	r3 := h.submit(h.commit(map[string]string{"n": "3"}), "fast", "feature") // not on any user branch: needs an owned ref
	h.until("the push to be refused", 5*time.Second, func() bool { return h.facts(r3).PushBlock != "" })
	if pb := h.facts(r3).PushBlock; !strings.HasPrefix(pb, blockRejected+": ") {
		t.Fatalf("push_block %q", pb)
	}

	// 4. A later probe fails with the token in its answer.
	h.gh.set(func(g *fakeGitHub) { g.probeCode = 502 })
	h.until("the failed probe", time.Minute, func() bool { return h.health("gha").LastError != "" })
	if h.health("gha").LastError == "" {
		t.Fatal("no provider_health.last_error to check")
	}

	// Let the outbox finish: its failures echo the token into hub logs only.
	h.gh.set(func(g *fakeGitHub) { delete(g.statusCode, "ciproxy/fast") })
	h.until("the outbox", 5*time.Second, func() bool {
		ps, err := h.db.PendingStatuses(ctx)
		return err == nil && len(ps) == 0
	})

	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + pushToken))
	secrets := map[string]string{"provider token": ghToken, "publication token": pushToken, "publication basic header": basic,
		"signed URL": ghSig, "bearer header": "Bearer " + ghToken}
	scan := func(when string) {
		t.Helper()
		entries, err := os.ReadDir(h.home)
		if err != nil {
			t.Fatal(err)
		}
		files := 0
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "ciproxy.db") {
				continue
			}
			files++
			b, err := os.ReadFile(filepath.Join(h.home, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			for what, secret := range secrets {
				if bytes.Contains(b, []byte(secret)) {
					t.Errorf("%s: %s holds the %s", when, e.Name(), what)
				}
			}
		}
		if files == 0 {
			t.Fatalf("%s: no database file in %s", when, h.home)
		}
	}
	scan("hub running (database and WAL)")
	h.stop()
	scan("hub stopped")
}
