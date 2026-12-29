package pki

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/store"
)

func TestLoadAndServerTLSAutoRenewal(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := Load(db); err == nil {
		t.Fatal("Load succeeded on empty store")
	}
	ca, err := LoadOrCreate(db)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(db)
	if err != nil {
		t.Fatalf("Load failed after LoadOrCreate: %v", err)
	}
	if string(loaded.PEM) != string(ca.PEM) {
		t.Fatal("loaded CA PEM mismatch")
	}

	now := time.Now().UTC()
	cfg, err := ca.serverTLSWithClock([]string{"localhost", "127.0.0.1"}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GetCertificate == nil {
		t.Fatal("expected GetCertificate callback")
	}
	first, err := cfg.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Still outside the 30-day renewal window -> cached cert is reused.
	now = first.Leaf.NotAfter.Add(-31 * 24 * time.Hour)
	second, err := cfg.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Leaf.SerialNumber.Cmp(second.Leaf.SerialNumber) != 0 {
		t.Fatal("unexpected early server certificate renewal")
	}
	// Inside the 30-day renewal window -> fresh cert is minted.
	now = first.Leaf.NotAfter.Add(-29 * 24 * time.Hour)
	renewed, err := cfg.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Leaf.SerialNumber.Cmp(renewed.Leaf.SerialNumber) == 0 {
		t.Fatal("server certificate was not auto-renewed within 30-day window")
	}
	if !renewed.Leaf.NotAfter.After(first.Leaf.NotAfter) {
		t.Fatalf("renewed NotAfter %v did not extend %v", renewed.Leaf.NotAfter, first.Leaf.NotAfter)
	}
}
