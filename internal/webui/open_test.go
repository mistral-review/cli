package webui

import (
	"errors"
	"testing"
)

// TestOpenWithoutOpenerIsNoOp proves the --no-browser mechanism: when no
// opener is registered (SetOpenFunc never called), Open is a silent no-op so
// the engine can call it unconditionally while the copyable links in the
// manual steps remain the way in.
func TestOpenWithoutOpenerIsNoOp(t *testing.T) {
	s, err := New()
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer s.Close()
	if err := s.Open("https://example.example/install"); err != nil {
		t.Errorf("Open without opener = %v, want nil no-op", err)
	}
}

func TestOpenDelegatesToRegisteredOpener(t *testing.T) {
	s, err := New()
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer s.Close()
	var got []string
	s.SetOpenFunc(func(url string) error {
		got = append(got, url)
		return nil
	})
	if err := s.Open("https://example.example/install"); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(got) != 1 || got[0] != "https://example.example/install" {
		t.Errorf("opener got %v, want the URL once", got)
	}
}

func TestOpenPropagatesOpenerFailure(t *testing.T) {
	s, err := New()
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	defer s.Close()
	s.SetOpenFunc(func(url string) error { return errors.New("no opener available") })
	if err := s.Open("https://example.example/install"); err == nil {
		t.Error("Open with failing opener = nil, want the error so the engine can log it")
	}
}
