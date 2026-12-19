package config

import (
	"testing"
)

// --port applies to one run; it must not become the saved port.
func TestSessionPortIsNotSaved(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.SetSessionPort(12345)
	if got := st.Get().Port; got != 12345 {
		t.Fatalf("session port: %d", got)
	}
	s, err := st.Update(func(s *Settings) { s.Theme = "dark" })
	if err != nil || s.Port != 12345 {
		t.Fatalf("update: %d %v", s.Port, err)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Get(); got.Port != Defaults().Port || got.Theme != "dark" {
		t.Fatalf("saved settings: port=%d theme=%s", got.Port, got.Theme)
	}
}
