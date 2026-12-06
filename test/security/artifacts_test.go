//go:build e2e

package security

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// escapes are request-path suffixes that try to leave an attempt's artifact
// directory: plain and encoded "..", encoded slashes, backslashes, absolute
// paths, a drive letter and a NUL. %s is the file name the attempt aims at.
var escapes = []string{
	"../%s",
	"../../%s",
	"../../../%s",
	"out/../../../%s",
	"%%2e%%2e/%%2e%%2e/%s",
	"%%2e%%2e%%2f%%2e%%2e%%2f%s",
	"..%%2f..%%2f..%%2f%s",
	"%%2E%%2E%%2F%%2E%%2E%%2F%s",
	"..%%5c..%%5c..%%5c%s",
	"..\\..\\..\\%s",
	"%%2f%s",
	"C:%%5c%s",
	"C:/%s",
	"out/%%00/%s",
	"./out/../../%s",
}

func expand(suffix, name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(suffix, "%s", name), "%%", "%")
}

// absoluteInto is an encoded absolute path to dir/name, as a request-path suffix.
func absoluteInto(dir, name string) string {
	return url.PathEscape(filepath.ToSlash(filepath.Join(dir, name)))
}

// TestArtifacts_TraversalRefused is claims T1 and T2: an artifact upload
// (worker) and download (client) stay inside the attempt's directory. Every
// escape attempt is refused with a non-2xx answer; no upload leaves a file
// anywhere under the temp root that holds the hub's home, and no download
// returns the client token file two levels up.
func TestArtifacts_TraversalRefused(t *testing.T) {
	h := startHub(t, hubOpts{})
	g := newRepo(t, oneJob)
	w := h.fakeWorker("local")
	w.hello()
	runID := h.submit(g, "a")
	la := w.waitAssign(30 * time.Second)
	auth := map[string]string{"Authorization": "Bearer " + w.token, wire.HeaderSession: w.session()}
	marker := "esc-" + randHex(t, 6)

	t.Run("worker upload", func(t *testing.T) {
		suffixes := []string{absoluteInto(h.root, marker+"-abs")}
		for i, s := range escapes {
			suffixes = append(suffixes, expand(s, marker+"-"+string(rune('a'+i))))
		}
		for _, s := range suffixes {
			target := "/v1/leases/" + la.LeaseID + "/artifacts/" + s
			st, body := raw(t, h.addr, "PUT", target, auth, []byte("escaped"))
			if st >= 200 && st < 300 {
				t.Errorf("PUT %s = %d %s, want a refusal", target, st, body)
			}
		}
		if st, body := raw(t, h.addr, "PUT", "/v1/leases/"+la.LeaseID+"/artifacts/out/ok.txt", auth, []byte("ok")); st != http.StatusNoContent {
			t.Fatalf("the clean upload out/ok.txt = %d %s, want 204", st, body)
		}
		if st, body := raw(t, h.addr, "PUT", "/v1/leases/"+la.LeaseID+"/artifacts/"+wire.ResultFile, auth, []byte("{}")); st != http.StatusBadRequest {
			t.Errorf("upload of %s as an artifact = %d %s, want 400", wire.ResultFile, st, body)
		}
		for rel := range files(t, h.root, nil) {
			if strings.Contains(rel, marker) {
				t.Errorf("an escape attempt left %s under the temp root", rel)
			}
		}
	})

	result, _ := json.Marshal(wire.Result{V: wire.ResultVersion, Attempt: la.LeaseID, Job: "a",
		Outcome: wire.OutcomePassed, Artifacts: wire.ArtifactsComplete})
	if st, body := call(t, "POST", h.url+"/v1/leases/"+la.LeaseID+"/result", w.token, w.session(), result); st != http.StatusOK {
		t.Fatalf("result = %d %s", st, body)
	}
	if r := h.waitRun(runID, 30*time.Second); r.State != wire.RunPassed {
		t.Fatalf("run = %s, want passed", r.State)
	}

	t.Run("client download", func(t *testing.T) {
		// The client token file is two levels above artifacts/<attempt>/.
		suffixes := []string{absoluteInto(h.home, "secrets/client.token")}
		for _, s := range []string{"../../%s", "out/../../../%s", "%%2e%%2e/%%2e%%2e/%s", "..%%2f..%%2f%s",
			"%%2e%%2e%%2f%%2e%%2e%%2f%s", "..%%5c..%%5c%s", "./../../%s"} {
			suffixes = append(suffixes, expand(s, "secrets/client.token"), expand(s, url.PathEscape("secrets/client.token")))
		}
		suffixes = append(suffixes, "..%5c..%5csecrets%5cclient.token", "..\\..\\secrets\\client.token")
		cauth := map[string]string{"Authorization": "Bearer " + h.client}
		for _, s := range suffixes {
			target := "/v1/runs/" + runID + "/legs/a/artifacts/" + s
			st, body := raw(t, h.addr, "GET", target, cauth, nil)
			if st >= 200 && st < 300 {
				t.Errorf("GET %s = %d, want a refusal", target, st)
			}
			assertAbsent(t, "GET "+target, body, map[string]string{"client token": h.client})
		}
		st, body := raw(t, h.addr, "GET", "/v1/runs/"+runID+"/legs/a/artifacts/out/ok.txt", cauth, nil)
		if st != http.StatusOK || string(body) != "ok" {
			t.Errorf("the clean download out/ok.txt = %d %q, want 200 ok", st, body)
		}
		st, body = raw(t, h.addr, "GET", "/v1/runs/"+runID+"/legs/a/artifacts/"+wire.ResultFile, cauth, nil)
		if st != http.StatusNotFound {
			t.Errorf("download of %s = %d %s, want 404", wire.ResultFile, st, body)
		}
		if _, err := os.Stat(filepath.Join(h.home, "secrets", "client.token")); err != nil {
			t.Fatalf("the target file must exist for the test to mean anything: %v", err)
		}
	})
}
