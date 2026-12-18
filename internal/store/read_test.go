package store

import (
	"errors"
	"testing"
	"time"
)

func TestReadSnapshotDoesNotBlockWriter(t *testing.T) {
	s := open(t)
	if err := SetMeta(s.DB, "snapshot", "before"); err != nil {
		t.Fatal(err)
	}
	err := s.Read(func(q Q) error {
		v, _, err := MetaValue(q, "snapshot")
		if err != nil || v != "before" {
			t.Fatalf("initial read: %s %v", v, err)
		}
		wrote := make(chan error, 1)
		go func() { wrote <- SetMeta(s.DB, "snapshot", "after") }()
		select {
		case err := <-wrote:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("snapshot holds the SQLite write lock")
		}
		v, _, err = MetaValue(q, "snapshot")
		if err != nil || v != "before" {
			t.Fatalf("inconsistent read: %s %v", v, err)
		}
		if err := SetMeta(q, "snapshot", "not allowed"); err == nil {
			t.Fatal("read callback allowed a write")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	v, _, err := MetaValue(s.DB, "snapshot")
	if err != nil || v != "after" {
		t.Fatalf("writer did not commit: %s %v", v, err)
	}
	stopped := errors.New("stop reading")
	if err := s.Read(func(Q) error { return stopped }); !errors.Is(err, stopped) {
		t.Fatalf("read error lost: %v", err)
	}
	if err := SetMeta(s.DB, "snapshot", "finished"); err != nil {
		t.Fatalf("failed read left an open transaction: %v", err)
	}
}
