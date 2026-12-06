package workerd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
)

// On Windows a rename over a file another handle holds open fails with
// "Access is denied"; the journal write must survive a brief holder (a reader,
// an antivirus scan) instead of failing a job's start closed.
func TestJournal_SaveSurvivesABriefReaderOnWindows(t *testing.T) {
	dir := t.TempDir()
	j := &journal{path: filepath.Join(dir, "leases.json")}
	if err := j.upsert(contain.Entry{Lease: "a1"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(j.path) // held open without delete sharing, as os.Open does on Windows
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(100 * time.Millisecond); f.Close() }()
	if err := j.upsert(contain.Entry{Lease: "a2"}); err != nil {
		t.Fatalf("upsert while a reader held the file briefly: %v", err)
	}
	got, err := j.load()
	if err != nil || len(got) != 2 {
		t.Fatalf("journal = %+v, %v; want both leases", got, err)
	}
}
