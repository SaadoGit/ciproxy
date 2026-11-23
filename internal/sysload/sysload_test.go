package sysload

import "testing"

func TestRead_Plausible(t *testing.T) {
	for i := range 2 { // the second call takes the delta path on Windows
		s, err := Read(t.TempDir())
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		t.Logf("sample %d: %+v", i, s)
		if s.CPU < 0 || s.CPU > 1 || s.MemFreeMB <= 0 || s.DiskFreeMB <= 0 {
			t.Fatalf("implausible sample %+v", s)
		}
	}
}

func TestRead_MissingDirFails(t *testing.T) {
	if _, err := Read(t.TempDir() + "/missing"); err == nil {
		t.Fatal("Read of a missing work directory succeeded")
	}
}
