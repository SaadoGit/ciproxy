package xcodecloud_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/xcodecloud"
)

// Placeholder IDs of testdata/vendor/appstoreconnect.
const (
	wfID          = "11111111-aaaa-bbbb-cccc-000000000001"
	repoID        = "44444444-aaaa-bbbb-cccc-000000000004"
	runID         = "33333333-aaaa-bbbb-cccc-000000000003"
	fixtureRef    = "_ciproxy/01hzx3k9m2n4p5q6r7s8t9v0w1"
	fixtureCommit = "0123456789abcdef0123456789abcdef01234567"
)

var t0 = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// rig is a fake App Store Connect: an API server that checks the JWT of every
// request against the test key, and a separate blob server for signed downloads.
type rig struct {
	t       *testing.T
	clk     *clock
	key     *ecdsa.PrivateKey
	mux     *http.ServeMux // API routes
	blobMux *http.ServeMux // signed-URL downloads
	srv     *httptest.Server
	blob    *httptest.Server

	mu       sync.Mutex
	log      []string // "METHOD request-uri" of every API request
	tokens   []string // the bearer token of every API request
	blobAuth []string // Authorization of every blob request: always empty
	sleeps   []time.Duration
}

func newRig(t *testing.T) *rig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader) // generated per run: no key literal in the repo
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, clk: &clock{t: t0}, key: key, mux: http.NewServeMux(), blobMux: http.NewServeMux()}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	r.blob = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		r.blobAuth = append(r.blobAuth, q.Header.Get("Authorization"))
		r.mu.Unlock()
		r.blobMux.ServeHTTP(w, q)
	}))
	t.Cleanup(r.srv.Close)
	t.Cleanup(r.blob.Close)
	return r
}

func (r *rig) serve(w http.ResponseWriter, q *http.Request) {
	tok := strings.TrimPrefix(q.Header.Get("Authorization"), "Bearer ")
	r.mu.Lock()
	r.log = append(r.log, q.Method+" "+q.URL.RequestURI())
	r.tokens = append(r.tokens, tok)
	r.mu.Unlock()
	if _, _, err := verifyJWT(tok, &r.key.PublicKey); err != nil {
		r.t.Errorf("API request with a bad token: %v", err)
		w.WriteHeader(http.StatusUnauthorized)
		w.Write(jsonField(fixture(r.t, "error_401.json"), "body"))
		return
	}
	r.mux.ServeHTTP(w, q)
}

func (r *rig) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.log...)
}

// adapter returns a new adapter over the rig on the rig's fake clock.
func (r *rig) adapter(mut ...func(*config.Provider)) *xcodecloud.Adapter {
	r.t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(r.key)
	if err != nil {
		r.t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	values := map[string]string{"env:KEY_ID": "EXAMPLEKID1", "env:ISSUER_ID": "00000000-0000-0000-0000-000000000000", "env:KEY": keyPEM}
	entry := config.Provider{
		ID: "xcc", Type: config.TypeXcodeCloud, KeyID: "env:KEY_ID", IssuerID: "env:ISSUER_ID", PrivateKey: "env:KEY",
		Workflows:      map[string]config.XcodeCloudFlow{"example-app/ios": {ID: wfID}},
		RefSyncTimeout: config.Duration(30 * time.Second),
	}
	for _, m := range mut {
		m(&entry)
	}
	a, err := xcodecloud.New(entry, xcodecloud.Options{
		BaseURL: r.srv.URL,
		Resolve: func(ref string) (string, error) { return values[ref], nil },
		Clock:   r.clk.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			r.mu.Lock()
			r.sleeps = append(r.sleeps, d)
			r.mu.Unlock()
			r.clk.Advance(d)
			return nil
		},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func (r *rig) request() provider.DispatchRequest {
	return provider.DispatchRequest{AttemptID: "attempt-1", RunID: "run-1", Project: "example-app", Job: manifest.Job{Name: "ios"},
		Commit: fixtureCommit, Ref: fixtureRef, CreatedAt: t0, Timeout: time.Hour}
}

// verifyJWT checks the structure and the raw R‖S ES256 signature of an
// App Store Connect token and returns its header and claims.
func verifyJWT(tok string, pub *ecdsa.PublicKey) (hdr, claims map[string]any, err error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, nil, fmt.Errorf("token has %d parts", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, nil, fmt.Errorf("signature is %d bytes (err %v), want 64 raw R‖S bytes", len(sig), err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, nil, fmt.Errorf("signature does not verify with the public key")
	}
	for i, dst := range []*map[string]any{&hdr, &claims} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(raw, dst) != nil {
			return nil, nil, fmt.Errorf("part %d is not base64url JSON", i)
		}
	}
	return hdr, claims, nil
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "vendor", "appstoreconnect", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// jsonField returns one top-level field of a JSON object.
func jsonField(b []byte, field string) []byte {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	return m[field]
}

// blobFixture is a fixture whose signed URLs point at the rig's blob server.
func (r *rig) blobFixture(name string) []byte {
	return []byte(strings.ReplaceAll(string(fixture(r.t, name)), "https://ci.example.com", r.blob.URL))
}

func reply(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

func replyJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	reply(w, status, b)
}
