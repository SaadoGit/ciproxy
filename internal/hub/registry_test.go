package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// R6-3 run registry: every run carries a title, a description and the name
// of the client whose token submitted it. Real hub, real SQLite, fake clock.

// post sends a submission with token and returns the status, the error body
// of a refusal and the answer of a 200.
func (h *harness) post(token string, in wire.SubmitRequest) (int, wire.ErrorBody, wire.SubmitResponse) {
	h.t.Helper()
	if in.SubmissionID == "" {
		h.subs++
		in.SubmissionID = fmt.Sprintf("sub-%d", h.subs)
	}
	if in.Project == "" {
		in.Project = "example-app"
	}
	b, _ := json.Marshal(in)
	req, err := http.NewRequest("POST", h.srv.URL+"/v1/runs", bytes.NewReader(b))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var eb wire.ErrorBody
	var out wire.SubmitResponse
	if resp.StatusCode == http.StatusOK {
		err = json.NewDecoder(resp.Body).Decode(&out)
	} else {
		err = json.NewDecoder(resp.Body).Decode(&eb)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return resp.StatusCode, eb, out
}

// submitReq submits in as testToken, uploads the commit if the hub asks, and
// returns the run ID.
func (h *harness) submitReq(in wire.SubmitRequest) string {
	h.t.Helper()
	s, eb, out := h.post(testToken, in)
	if s != http.StatusOK {
		h.t.Fatalf("submit: %d %+v", s, eb)
	}
	if out.Source == wire.SourcePending {
		if s := h.upload(out.RunID, in.Commit, out.Have); s != http.StatusNoContent {
			h.t.Fatalf("upload: %d", s)
		}
	}
	return out.RunID
}

func (h *harness) runCount() int {
	h.t.Helper()
	runs, err := h.db.ListRuns(context.Background(), 100)
	if err != nil {
		h.t.Fatal(err)
	}
	return len(runs)
}

func TestRegistry_RequireTitleRefusesUntitledSubmission(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	h.cfg.Hub.RequireTitle = true
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})

	for _, title := range []string{"", "   "} {
		s, eb, _ := h.post(testToken, wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast", Title: title})
		if s != http.StatusBadRequest || eb.Code != wire.CodeInvalid || !strings.HasPrefix(eb.Message, "title:") {
			t.Fatalf("title %q under require_title: %d %+v, want 400 invalid naming the title", title, s, eb)
		}
	}
	if n := h.runCount(); n != 0 {
		t.Fatalf("%d runs after refused submissions, want none", n)
	}
	r := h.submitReq(wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast", Title: "nightly check"})
	if got := h.run(r); got.Title != "nightly check" {
		t.Fatalf("titled run = %+v", got)
	}

	// With require_title off (the default), a v0.1 body without texts is accepted.
	h.stop()
	h.cfg.Hub.RequireTitle = false
	h.start()
	r2 := h.submitReq(wire.SubmitRequest{Commit: c, Branch: "other", Target: "fast"})
	if got := h.run(r2); got.Title != "" || got.Description != "" || got.Client != testClient {
		t.Fatalf("untitled run = %+v", got)
	}
}

func TestRegistry_ClientAttributedFromToken(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	const phoneToken = "test-token-phone"
	h.clients = append(h.clients, Client{Name: "phone", Token: phoneToken})
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})

	s, eb, out := h.post(phoneToken, wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast", Title: "from the phone"})
	if s != http.StatusOK {
		t.Fatalf("submit as phone: %d %+v", s, eb)
	}
	laptop := h.submitReq(wire.SubmitRequest{Commit: c, Branch: "other", Target: "fast"})
	if got := h.run(out.RunID); got.Client != "phone" {
		t.Fatalf("run submitted with the phone token: client %q, want phone", got.Client)
	}
	if got := h.run(laptop); got.Client != testClient {
		t.Fatalf("run submitted with the laptop token: client %q, want %s", got.Client, testClient)
	}
	var st wire.Status
	if s := h.call("GET", "/v1/status", nil, &st); s != http.StatusOK {
		t.Fatalf("status: %d", s)
	}
	clients := map[string]string{}
	for _, r := range st.Runs {
		clients[r.ID] = r.Client
	}
	if clients[out.RunID] != "phone" || clients[laptop] != testClient {
		t.Fatalf("status clients = %v", clients)
	}

	// The caller cannot name the client: the body field is refused.
	body := `{"submission_id":"forged","project":"example-app","commit":"` + c + `","branch":"x","target":"fast","client":"someone"}`
	resp := h.do("POST", "/v1/runs", strings.NewReader(body))
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a body naming its client: %d, want 400", resp.StatusCode)
	}
}

func TestRegistry_SecretsInTextsStoredRedacted(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	const secret = "s3cr3t-value-123"
	h.redact = []string{secret}
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})

	r := h.submitReq(wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast",
		Title: "deploy with " + secret, Description: "token " + testToken + "\nsecond line"})
	got := h.run(r)
	if got.Title != "deploy with ***" || got.Description != "token ***\nsecond line" {
		t.Fatalf("served texts = %q / %q, want both redacted", got.Title, got.Description)
	}
	d, err := h.db.GetRun(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d.Run.Title+d.Run.Description, secret) || strings.Contains(d.Run.Description, testToken) {
		t.Fatalf("stored texts carry a credential: %q / %q", d.Run.Title, d.Run.Description)
	}
}

func TestRegistry_ControlCharactersAndOversizeRefused(t *testing.T) {
	h := newHarness(t)
	h.hosted("gha", 50, linux)
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})

	for _, tc := range []struct{ name, title, desc string }{
		{"newline in title", "two\nlines", ""},
		{"tab in title", "a\tb", ""},
		{"escape in title", "\x1b[31mred", ""},
		{"title over 120 bytes", strings.Repeat("é", 61), ""}, // 122 bytes, 61 runes
		{"carriage return in description", "ok", "a\r\nb"},
		{"NUL in description", "ok", "a\x00b"},
		{"C1 control in description", "ok", "a\u0085b"},
		{"description over 2000 bytes", "ok", strings.Repeat("x", 2001)},
	} {
		s, eb, _ := h.post(testToken, wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast", Title: tc.title, Description: tc.desc})
		if s != http.StatusBadRequest || eb.Code != wire.CodeInvalid {
			t.Errorf("%s: %d %+v, want 400 invalid", tc.name, s, eb)
		}
	}
	if n := h.runCount(); n != 0 {
		t.Fatalf("%d runs after refused submissions, want none", n)
	}
	// At the limits, with newlines in the description, it is accepted.
	title, desc := strings.Repeat("t", wire.MaxTitleBytes), strings.Repeat("line\n", wire.MaxDescriptionBytes/5)
	r := h.submitReq(wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast", Title: title, Description: desc})
	if got := h.run(r); got.Title != title || got.Description != desc {
		t.Fatalf("texts at the limits not kept: %d / %d bytes", len(got.Title), len(got.Description))
	}
}

// Title and description are not inputs: a retitled run of the same commit is
// a cached green, and a replayed submission_id keeps the first texts.
func TestRegistry_TextsDoNotChangeCacheOrReplay(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})

	r1 := h.submitReq(wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast", Title: "first", Description: "one"})
	if run := h.finished(r1); run.State != wire.RunPassed {
		t.Fatalf("first run %s", run.State)
	}
	r2 := h.submitReq(wire.SubmitRequest{Commit: c, Branch: "main", Target: "fast", Title: "second", Description: "two"})
	expectLeg(t, h.leg(r2, "fast"), wire.LegPassed, wire.ReasonCached)
	if gha.Vendor().Builds() != 1 {
		t.Fatalf("builds %d, want 1: the retitled run must hit the cache", gha.Vendor().Builds())
	}
	d1, _ := h.db.GetRun(context.Background(), r1)
	d2, _ := h.db.GetRun(context.Background(), r2)
	if d1.Legs[0].InputHash != d2.Legs[0].InputHash {
		t.Fatalf("input hash changed with the title: %s vs %s", d1.Legs[0].InputHash, d2.Legs[0].InputHash)
	}

	s, eb, out := h.post(testToken, wire.SubmitRequest{SubmissionID: "sub-2", Commit: c, Branch: "main", Target: "fast",
		Title: "renamed", Description: "changed"})
	if s != http.StatusOK || out.RunID != r2 {
		t.Fatalf("replay: %d %+v %+v, want run %s", s, eb, out, r2)
	}
	if got := h.run(r2); got.Title != "second" || got.Description != "two" {
		t.Fatalf("replay changed the texts: %q / %q", got.Title, got.Description)
	}
}
